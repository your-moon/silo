// Package gitlab reads what a runner's log does not say about a pipeline: why GitLab started it, for which commit and
// merge request, how it ended, and what its jobs are called. The Reader only reads (a token with read_api is enough),
// asks about each pipeline until it has settled, and keeps the answers in one file. The AutoCanceler is the one part
// that changes something in GitLab, and only when auto_cancel of fleet.yaml says so.
package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MR is the merge request a pipeline belongs to.
type MR struct {
	IID    int64  `json:"iid"`
	Title  string `json:"title"`
	Branch string `json:"branch,omitempty"` // the branch it merges
}

// Job is one job of a pipeline as GitLab names it.
type Job struct {
	Name    string `json:"name"`
	Stage   string `json:"stage,omitempty"`
	Status  string `json:"status,omitempty"`
	Allowed bool   `json:"allowed,omitempty"` // allow_failure: its failure does not fail the pipeline

	Tags []string `json:"tags,omitempty"` // a runner must have them all to take it
}

// Info is what GitLab says about one pipeline.
type Info struct {
	Source string        `json:"source,omitempty"` // push, merge_request_event, schedule, web, ...
	Ref    string        `json:"ref,omitempty"`
	SHA    string        `json:"sha,omitempty"`
	Status string        `json:"status,omitempty"` // success, failed, canceled, skipped, manual, running, pending, ...
	Title  string        `json:"title,omitempty"`  // of the commit
	By     string        `json:"by,omitempty"`     // the name of who started it
	MR     *MR           `json:"mr,omitempty"`
	Jobs   map[int64]Job `json:"jobs,omitempty"`
	At     time.Time     `json:"at"`               // when GitLab was asked
	Hidden bool          `json:"hidden,omitempty"` // the token cannot see it, or it was deleted
	Asked  int           `json:"asked,omitempty"`  // which questions were asked, see questions
}

// Settled tells whether GitLab is done with the pipeline: only a new job in it can change the answer.
func (i Info) Settled() bool {
	switch i.Status {
	case "success", "failed", "canceled", "skipped", "manual":
		return true
	}
	return false
}

// Ref names a pipeline Silo has seen a job of. End is the last time it saw one end or run.
type Ref struct {
	Project, Pipeline int64
	End               time.Time
}

const (
	perRound   = 50 // pipelines asked about in one round: a first start catches up over some minutes, not in one burst
	every      = 20 * time.Second
	maxPause   = 10 * time.Minute
	openAgain  = time.Minute    // a pipeline still going is asked about this often
	oldAgain   = 6 * time.Hour  // and this often once none of its jobs ran for a day
	hideAgain  = 24 * time.Hour // a pipeline the token cannot see
	maxAnswer  = 8 << 20
	maxPages   = 5
	fileFormat = 1
	questions  = 1 // raised when Info gets a field: older answers stay in use and are asked for again, last
)

// Reader asks GitLab about the pipelines Want names and remembers the answers.
type Reader struct {
	Base  func() string          // GitLab's address, empty: nothing is asked
	Token func() (string, error) // read before every round, so a new token needs no restart
	Want  func() []Ref           // newest first
	Path  string                 // where the answers are kept
	Now   func() time.Time
	Open  func() []Project // those with a pipeline still going, may be nil

	client *http.Client
	mu     sync.Mutex
	known  map[string]Info
	err    string
	left   int
	rev    atomic.Uint64 // see Rev

	projects map[string]*projectQueue // by path: what waits, kept in memory only
	heard    time.Time
	capped   bool
	queueErr string
}

// New reads the answers of an earlier run back from path.
func New(path string) *Reader {
	r := &Reader{Path: path, Now: time.Now, known: map[string]Info{}, client: &http.Client{
		Timeout: 20 * time.Second,
		// Go forwards a PRIVATE-TOKEN header to wherever a redirect points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var f file
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &f) == nil && f.Format == fileFormat && f.Pipelines != nil {
		r.known = f.Pipelines
	}
	return r
}

type file struct {
	Format    int             `json:"format"`
	Pipelines map[string]Info `json:"pipelines"`
}

func key(project, pipeline int64) string {
	return strconv.FormatInt(project, 10) + "/" + strconv.FormatInt(pipeline, 10)
}

// Get is what GitLab last said about a pipeline. A nil Reader knows nothing.
func (r *Reader) Get(project, pipeline int64) (Info, bool) {
	if r == nil {
		return Info{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	i, ok := r.known[key(project, pipeline)]
	return i, ok && !i.Hidden
}

// Rev changes when a round learned something about a pipeline or forgot one, so what was made from Get is out of date.
// The same answer again does not change it, nor does what waits (see Waiting). A nil Reader stays at 0.
func (r *Reader) Rev() uint64 {
	if r == nil {
		return 0
	}
	return r.rev.Load()
}

// tellsMore says b holds something a does not, apart from when and how it was asked.
func tellsMore(a, b Info) bool {
	a.At, a.Asked = b.At, b.Asked
	return !reflect.DeepEqual(a, b)
}

// State is the last error, empty when GitLab answers, and how many pipelines it has yet to be asked about.
func (r *Reader) State() (err string, left int) {
	if r == nil {
		return "", 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err, r.left
}

// Run asks until ctx ends. After an error it waits longer each time.
func (r *Reader) Run(ctx context.Context) {
	go r.runQueue(ctx)
	pause := every
	for {
		if err := r.Round(ctx); err != nil {
			pause = min(2*pause, maxPause)
		} else {
			pause = every
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

func (r *Reader) due(i Info, ok bool, ref Ref, now time.Time) bool {
	switch {
	case !ok:
		return true
	case i.Hidden:
		return now.Sub(i.At) > hideAgain
	case i.Settled():
		return ref.End.After(i.At) // a job ran since: a retry, or a manual step
	case now.Sub(ref.End) > 24*time.Hour:
		return now.Sub(i.At) > oldAgain
	}
	return now.Sub(i.At) >= openAgain
}

// Round asks about the pipelines that are due, newest first, and forgets the ones no longer wanted.
func (r *Reader) Round(ctx context.Context) error {
	refs := r.Want()
	now := r.Now()
	wanted := make(map[string]bool, len(refs))
	var due, old []Ref
	r.mu.Lock()
	for _, ref := range refs {
		k := key(ref.Project, ref.Pipeline)
		wanted[k] = true
		if i, ok := r.known[k]; r.due(i, ok, ref, now) {
			due = append(due, ref)
		} else if i.Asked < questions && !i.Hidden {
			old = append(old, ref)
		}
	}
	due = append(due, old...)
	changed, news := false, false // news: more than the time of asking changed
	for k := range r.known {
		if !wanted[k] {
			delete(r.known, k)
			changed, news = true, true
		}
	}
	r.left = len(due)
	r.mu.Unlock()

	base := strings.TrimRight(r.Base(), "/")
	err := usable(base)
	var token string
	if err == nil && len(due) > 0 {
		token, err = r.Token()
	}
	mrs := map[string]*MR{}
	for n := 0; err == nil && n < len(due) && n < perRound; n++ {
		ref := due[n]
		var i Info
		if i, err = r.ask(ctx, base, token, ref, mrs); err != nil {
			break
		}
		i.At, i.Asked = now, questions
		r.mu.Lock()
		k := key(ref.Project, ref.Pipeline)
		was, had := r.known[k]
		news = news || !had || tellsMore(was, i)
		r.known[k] = i
		r.left--
		r.mu.Unlock()
		changed = true
	}
	if ctx.Err() != nil {
		err = nil
	}
	if news {
		r.rev.Add(1) // once a round, however many answers: every page is made again after it
	}
	if changed {
		if serr := r.save(); err == nil {
			err = serr
		}
	}
	r.mu.Lock()
	r.err = ""
	if err != nil {
		r.err = err.Error()
	}
	r.mu.Unlock()
	return err
}

// usable refuses to send the token in clear text over a network.
func usable(base string) error {
	u, err := url.Parse(base)
	if err != nil || base == "" || u.Host == "" {
		return errors.New("gitlab_url is not set in fleet.yaml")
	}
	if h := u.Hostname(); u.Scheme != "https" && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return errors.New("gitlab_url is not https: the token is not sent")
	}
	return nil
}

func (r *Reader) save() error {
	r.mu.Lock()
	b, err := json.Marshal(file{fileFormat, r.known})
	r.mu.Unlock()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.Path), ".gitlab-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), r.Path)
}

var (
	errHidden = errors.New("not found")
	errToken  = errors.New("GitLab refused the token (401)")
)

// ask puts together what several addresses say about one pipeline.
func (r *Reader) ask(ctx context.Context, base, token string, ref Ref, mrs map[string]*MR) (Info, error) {
	project := fmt.Sprintf("%s/api/v4/projects/%d", base, ref.Project)
	var p struct {
		Source, Ref, SHA, Status string
		User                     struct{ Name string }
	}
	at := fmt.Sprintf("%s/pipelines/%d", project, ref.Pipeline)
	if _, err := r.get(ctx, at, token, &p); err != nil {
		if errors.Is(err, errHidden) {
			return Info{Hidden: true}, nil
		}
		return Info{}, err
	}
	i := Info{Source: p.Source, Ref: p.Ref, SHA: p.SHA, Status: p.Status, By: p.User.Name, Jobs: map[int64]Job{}}
	for next := "1"; next != "" && len(i.Jobs) < maxPages*100; {
		var js []struct {
			ID                  int64
			Name, Stage, Status string
			AllowFailure        bool     `json:"allow_failure"`
			Tags                []string `json:"tag_list"`
			Commit              struct{ Title string }
		}
		h, err := r.get(ctx, at+"/jobs?include_retried=true&per_page=100&page="+url.QueryEscape(next), token, &js)
		if errors.Is(err, errHidden) {
			break
		}
		if err != nil {
			return Info{}, err
		}
		for _, j := range js {
			i.Jobs[j.ID] = Job{Name: j.Name, Stage: j.Stage, Status: j.Status, Allowed: j.AllowFailure, Tags: j.Tags}
			i.Title = j.Commit.Title
		}
		if next = h.Get("X-Next-Page"); len(js) == 0 {
			break
		}
	}
	mr, err := r.mr(ctx, project, token, p.Ref, p.SHA, mrs)
	if err != nil {
		return Info{}, err
	}
	i.MR = mr
	return i, nil
}

type mrAnswer struct {
	IID          int64
	Title, SHA   string
	SourceBranch string `json:"source_branch"`
	MergeSHA     string `json:"merge_commit_sha"`
	SquashSHA    string `json:"squash_commit_sha"`
}

// mr is the merge request a pipeline ran for: the one its ref names, or else the one that brought its commit, which is
// how the pipeline after a merge is known to belong to it.
func (r *Reader) mr(ctx context.Context, project, token, ref, sha string, mrs map[string]*MR) (*MR, error) {
	path := ""
	if rest, ok := strings.CutPrefix(ref, "refs/merge-requests/"); ok {
		iid, _, _ := strings.Cut(rest, "/")
		if n, err := strconv.ParseInt(iid, 10, 64); err == nil {
			path = fmt.Sprintf("%s/merge_requests/%d", project, n)
		}
	} else if sha != "" {
		path = project + "/repository/commits/" + url.PathEscape(sha) + "/merge_requests"
	}
	if path == "" {
		return nil, nil
	}
	if m, ok := mrs[path]; ok {
		return m, nil
	}
	var of []mrAnswer
	var err error
	if strings.HasSuffix(path, "/merge_requests") {
		_, err = r.get(ctx, path, token, &of)
	} else {
		of = make([]mrAnswer, 1)
		_, err = r.get(ctx, path, token, &of[0])
	}
	if err != nil && !errors.Is(err, errHidden) {
		return nil, err
	}
	var m *MR
	for k, a := range of {
		own := sha != "" && (a.MergeSHA == sha || a.SquashSHA == sha || a.SHA == sha)
		if a.IID > 0 && (k == 0 || own) {
			m = &MR{IID: a.IID, Title: a.Title, Branch: a.SourceBranch}
		}
		if own {
			break
		}
	}
	mrs[path] = m
	return m, nil
}

func (r *Reader) get(ctx context.Context, at, token string, into any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at, nil)
	if err != nil {
		return nil, err
	}
	return r.send(req, token, into)
}

func (r *Reader) send(req *http.Request, token string, into any) (http.Header, error) {
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("User-Agent", "silo")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, errors.New("GitLab cannot be reached")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusForbidden:
		return nil, fmt.Errorf("%w%s", errHidden, refusal(token, resp.Body))
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("%w%s", errToken, refusal(token, resp.Body))
	default:
		return nil, fmt.Errorf("GitLab answered %d%s", resp.StatusCode, refusal(token, resp.Body))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(into); err != nil {
		return nil, errors.New("GitLab's answer could not be read")
	}
	return resp.Header, nil
}
