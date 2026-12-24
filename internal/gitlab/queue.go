package gitlab

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A runner's log only counts the jobs in line. Which ones they are is what GitLab knows: the Reader asks it, keeps the
// last answer in memory and writes none of it to disk.

// Pending is a job no runner has taken yet.
type Pending struct {
	ProjectID, PipelineID, JobID int64
	Project                      string // full path
	Name                         string
	Tags                         []string
	Stuck                        bool // no runner that is online takes its tags
	Since                        time.Time
	Ref                          string
	By                           string // the name of who started the pipeline
	MR                           *MR
}

// Queue is what was waiting when GitLab was last asked: the last answer of every project, put together.
type Queue struct {
	At      time.Time // the oldest answer that names a job, else the last round that was answered
	Heard   time.Time // the last round that was answered, zero: never
	Jobs    []Pending
	Partial bool // a project had more jobs than were read
	Capped  bool // more projects were active than are asked about
}

// Project is one the Reader asks about.
type Project struct {
	ID   int64
	Path string // full path
}

const (
	queueEvery  = 25 * time.Second
	active      = 48 * time.Hour // GitLab drops a job nobody takes within a day, so older projects have none
	maxProjects = 100
	// GitLab names the jobs of one project per request. So a round asks about some of the projects, a few at a time:
	// those where something waits or runs every time, the others in turns.
	perQueueRound = 30
	minTurns      = 10 // places of a round kept for the others, however many are busy
	atOnce        = 4
	jobPages      = 4               // of 50 jobs per project
	keepAnswer    = 5 * time.Minute // a project's answer is listed this long
	maxSaid       = 160             // of GitLab's own words about a refusal
)

const queueQuery = `query($p:ID!,$after:String){project(fullPath:$p){jobs(statuses:[PENDING],first:50,after:$after){` +
	`nodes{id name stuck tags queuedAt createdAt pipeline{id ... on Pipeline{ref user{name} mergeRequest{iid title}}}}` +
	`pageInfo{hasNextPage endCursor}}}}`

// projectQueue is what is known about one project.
type projectQueue struct {
	Project
	rank      int // by last activity, the most recent first
	jobs      []Pending
	partial   bool
	at, tried time.Time // the last answer and the last question
}

// waits says the last answer named a job and is still listed.
func (p *projectQueue) waits(now time.Time) bool {
	return len(p.jobs) > 0 && now.Sub(p.at) <= keepAnswer
}

// Waiting is the last answers and the last error, empty when GitLab answered everything. A nil Reader knows nothing.
func (r *Reader) Waiting() (Queue, string) {
	if r == nil {
		return Queue{}, ""
	}
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	q := Queue{At: r.heard, Heard: r.heard, Capped: r.capped}
	var oldest time.Time
	for _, p := range r.projects {
		if !p.waits(now) {
			continue
		}
		q.Jobs = append(q.Jobs, p.jobs...)
		q.Partial = q.Partial || p.partial
		if oldest.IsZero() || p.at.Before(oldest) {
			oldest = p.at
		}
	}
	if !oldest.IsZero() {
		q.At = oldest
	}
	slices.SortFunc(q.Jobs, func(a, b Pending) int { return cmp.Compare(a.JobID, b.JobID) })
	return q, r.queueErr
}

func (r *Reader) runQueue(ctx context.Context) {
	pause := queueEvery
	for {
		if err := r.QueueRound(ctx); err != nil {
			pause = min(2*pause, maxPause)
		} else {
			pause = queueEvery
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// QueueRound asks which jobs wait now. A project that cannot be asked keeps its earlier answer. The error is set only
// when nothing was answered.
func (r *Reader) QueueRound(ctx context.Context) error {
	answered, said, err := r.askQueue(ctx)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		said = err.Error()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queueErr = said
	if answered {
		return nil
	}
	return errors.New(said)
}

// askQueue runs one round. answered says GitLab answered something, said is the first thing that went wrong on the way.
func (r *Reader) askQueue(ctx context.Context) (answered bool, said string, err error) {
	base := strings.TrimRight(r.Base(), "/")
	if err := usable(base); err != nil {
		return false, "", err
	}
	token, err := r.Token()
	if err != nil || token == "" {
		return false, "", errors.New("the GitLab token cannot be read") // not the error itself: it names the file
	}
	now := r.Now()
	var listed []struct {
		ID   int64
		Path string `json:"path_with_namespace"`
	}
	h, lerr := r.get(ctx, base+"/api/v4/projects?simple=true&order_by=last_activity_at&per_page="+strconv.Itoa(maxProjects)+
		"&last_activity_after="+url.QueryEscape(now.Add(-active).UTC().Format(time.RFC3339)), token, &listed)
	if errors.Is(lerr, errToken) {
		return false, "", lerr
	}
	if errors.Is(lerr, errHidden) {
		lerr = errors.New("GitLab does not let the token list projects" + strings.TrimPrefix(lerr.Error(), errHidden.Error()))
	}
	var open []Project
	if r.Open != nil {
		open = r.Open()
	}

	r.mu.Lock()
	if r.projects == nil {
		r.projects = map[string]*projectQueue{}
	}
	know := func(p Project) *projectQueue {
		if r.projects[p.Path] == nil {
			r.projects[p.Path] = &projectQueue{Project: p, rank: maxProjects}
		}
		return r.projects[p.Path]
	}
	busy, keep := map[string]bool{}, map[string]bool{}
	for _, p := range open {
		if p.Path != "" {
			know(p)
			busy[p.Path], keep[p.Path] = true, true
		}
	}
	if lerr == nil {
		r.capped = h.Get("X-Next-Page") != ""
		for i, p := range listed[:min(len(listed), maxProjects)] {
			if p.Path != "" {
				know(Project{p.ID, p.Path}).rank = i
				keep[p.Path] = true
			}
		}
	}
	first := true
	var soon, turn []*projectQueue
	for path, p := range r.projects {
		waits := p.waits(now)
		// Without the list nothing is forgotten. A job stuck for days stays, however quiet its project has been since.
		if lerr == nil && !keep[path] && !waits {
			delete(r.projects, path)
			continue
		}
		first = first && p.tried.IsZero()
		if waits || busy[path] {
			soon = append(soon, p)
		} else {
			turn = append(turn, p)
		}
	}
	// The one asked longest ago is next; among those never asked, the most recently active.
	next := func(a, b *projectQueue) int {
		return cmp.Or(a.tried.Compare(b.tried), cmp.Compare(a.rank, b.rank), cmp.Compare(a.Path, b.Path))
	}
	slices.SortFunc(soon, next)
	slices.SortFunc(turn, next)
	if !first { // a start asks everything once
		soon = soon[:min(len(soon), perQueueRound-min(minTurns, len(turn)))]
		turn = turn[:min(len(turn), perQueueRound-len(soon))]
	}
	ask := append(soon, turn...)
	r.mu.Unlock()

	got := make([]struct {
		jobs    []Pending
		partial bool
		err     error
	}, len(ask))
	var wg sync.WaitGroup
	free := make(chan struct{}, atOnce)
	for i, p := range ask {
		free <- struct{}{}
		wg.Add(1)
		go func(i int, p Project) {
			defer func() { <-free; wg.Done() }()
			got[i].jobs, got[i].partial, got[i].err = r.askProject(ctx, base, token, p)
		}(i, p.Project)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	answered = lerr == nil && len(ask) == 0
	if lerr != nil {
		said = lerr.Error()
	}
	for i, p := range ask {
		p.tried = now
		if got[i].err != nil {
			said = cmp.Or(said, got[i].err.Error())
			continue
		}
		p.jobs, p.partial, p.at = got[i].jobs, got[i].partial, now
		answered = true
	}
	if answered {
		r.heard = now
	}
	if !answered && said == "" {
		said = "GitLab has not answered"
	}
	return answered, said, nil
}

type jobsAnswer struct {
	Errors []struct{ Message string }
	Data   struct {
		Project *struct {
			Jobs *struct {
				Nodes []struct {
					ID, Name            string
					Stuck               bool
					Tags                []string
					QueuedAt, CreatedAt time.Time
					Pipeline            *struct {
						ID, Ref      string
						User         *struct{ Name string }
						MergeRequest *struct{ IID, Title string }
					}
				}
				PageInfo struct {
					HasNextPage bool
					EndCursor   string
				}
			}
		}
	}
}

// askProject reads the waiting jobs of one project, page by page.
func (r *Reader) askProject(ctx context.Context, base, token string, p Project) (jobs []Pending, partial bool, err error) {
	after := ""
	had := map[int64]bool{}
	for range jobPages {
		a, err := r.post(ctx, base, token, p.Path, after)
		if err != nil {
			return nil, false, err
		}
		if a.Data.Project == nil || a.Data.Project.Jobs == nil {
			return jobs, false, nil // no right to see its jobs
		}
		for _, n := range a.Data.Project.Jobs.Nodes {
			id := gid(n.ID)
			if id == 0 || had[id] || n.Pipeline == nil {
				continue
			}
			had[id] = true
			j := Pending{ProjectID: p.ID, Project: p.Path, PipelineID: gid(n.Pipeline.ID), JobID: id, Name: n.Name, Tags: n.Tags, Stuck: n.Stuck, Since: n.QueuedAt, Ref: n.Pipeline.Ref}
			if j.Since.IsZero() {
				j.Since = n.CreatedAt
			}
			if u := n.Pipeline.User; u != nil {
				j.By = u.Name
			}
			if m := n.Pipeline.MergeRequest; m != nil {
				iid, _ := strconv.ParseInt(m.IID, 10, 64)
				j.MR = &MR{IID: iid, Title: m.Title}
			}
			jobs = append(jobs, j)
		}
		page := a.Data.Project.Jobs.PageInfo
		if !page.HasNextPage {
			return jobs, false, nil
		}
		after = page.EndCursor
	}
	return jobs, true, nil
}

// post asks one question. It only reads.
func (r *Reader) post(ctx context.Context, base, token, path, after string) (jobsAnswer, error) {
	var out jobsAnswer
	v := map[string]any{"p": path}
	if after != "" {
		v["after"] = after
	}
	body, err := json.Marshal(map[string]any{"query": queueQuery, "variables": v})
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/graphql", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	if _, err := r.send(req, token, &out); err != nil {
		if errors.Is(err, errHidden) {
			err = errors.New("GitLab does not let the token use GraphQL" + strings.TrimPrefix(err.Error(), errHidden.Error()))
		}
		return out, err
	}
	if len(out.Errors) > 0 {
		return out, fmt.Errorf("GitLab refused the question about waiting jobs%s", said(token, out.Errors[0].Message))
	}
	return out, nil
}

// gid is the number at the end of a GraphQL id such as gid://gitlab/Ci::Build/7.
func gid(s string) int64 {
	n, _ := strconv.ParseInt(s[strings.LastIndexByte(s, '/')+1:], 10, 64)
	return n
}
