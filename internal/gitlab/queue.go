package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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

// Queue is what was waiting when GitLab was last asked.
type Queue struct {
	At      time.Time // zero: never answered
	Jobs    []Pending
	Partial bool // a project had more jobs than were read
	Capped  bool // more projects were active than are asked about
}

const (
	queueEvery  = 25 * time.Second
	active      = 48 * time.Hour // GitLab drops a job nobody takes within a day, so older projects have none
	maxProjects = 100
	// batch is how many projects one request asks about. GitLab lets a query name the jobs of one project only and
	// caps the cost of a request at 300, about ten of these.
	batch    = 8
	jobPages = 4 // of 50 jobs per project
)

const queueQuery = `query($p:ID!,$after:String){project(fullPath:$p){jobs(statuses:[PENDING],first:50,after:$after){` +
	`nodes{id name stuck tags queuedAt createdAt pipeline{id ... on Pipeline{ref user{name} mergeRequest{iid title}}}}` +
	`pageInfo{hasNextPage endCursor}}}}`

// Waiting is the last answer and the last error, empty when GitLab answered. A nil Reader knows nothing.
func (r *Reader) Waiting() (Queue, string) {
	if r == nil {
		return Queue{}, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queue, r.queueErr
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

// QueueRound asks which jobs wait now. After an error the earlier answer stays.
func (r *Reader) QueueRound(ctx context.Context) error {
	q, err := r.askQueue(ctx)
	if ctx.Err() != nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queueErr = ""
	if err != nil {
		r.queueErr = err.Error()
		return err
	}
	r.queue = q
	return nil
}

type project struct {
	id    int64
	path  string
	after string
}

type jobsAnswer struct {
	Errors []struct{} `json:"errors"`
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
	} `json:"data"`
}

func (r *Reader) askQueue(ctx context.Context) (Queue, error) {
	base := strings.TrimRight(r.Base(), "/")
	if err := usable(base); err != nil {
		return Queue{}, err
	}
	token, err := r.Token()
	if err != nil || token == "" {
		return Queue{}, errors.New("the GitLab token cannot be read") // not the error itself: it names the file
	}
	now := r.Now()
	q := Queue{At: now}
	var listed []struct {
		ID   int64
		Path string `json:"path_with_namespace"`
	}
	h, err := r.get(ctx, base+"/api/v4/projects?simple=true&order_by=last_activity_at&per_page="+strconv.Itoa(maxProjects)+
		"&last_activity_after="+url.QueryEscape(now.Add(-active).UTC().Format(time.RFC3339)), token, &listed)
	if err != nil {
		return Queue{}, listErr(err)
	}
	q.Capped = h.Get("X-Next-Page") != ""
	var ask []project
	seen := map[string]bool{}
	add := func(id int64, path string) {
		if path != "" && !seen[path] {
			seen[path] = true
			ask = append(ask, project{id: id, path: path})
		}
	}
	for _, p := range listed[:min(len(listed), maxProjects)] {
		add(p.ID, p.Path)
	}
	// A project that had a job waiting is asked again, however long ago its last activity was.
	old, _ := r.Waiting()
	for _, j := range old.Jobs {
		add(j.ProjectID, j.Project)
	}
	had := map[int64]bool{}
	for page := 0; page < jobPages && len(ask) > 0; page++ {
		var more []project
		for len(ask) > 0 {
			some := ask[:min(batch, len(ask))]
			ask = ask[len(some):]
			answers, err := r.post(ctx, base, token, some)
			if err != nil {
				return Queue{}, err
			}
			for k, a := range answers {
				p := some[k]
				if a.Data.Project == nil || a.Data.Project.Jobs == nil {
					continue // no right to see its jobs
				}
				for _, n := range a.Data.Project.Jobs.Nodes {
					id := gid(n.ID)
					if id == 0 || had[id] || n.Pipeline == nil {
						continue
					}
					had[id] = true
					j := Pending{ProjectID: p.id, Project: p.path, PipelineID: gid(n.Pipeline.ID), JobID: id, Name: n.Name, Tags: n.Tags, Stuck: n.Stuck, Since: n.QueuedAt, Ref: n.Pipeline.Ref}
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
					q.Jobs = append(q.Jobs, j)
				}
				if i := a.Data.Project.Jobs.PageInfo; i.HasNextPage {
					p.after = i.EndCursor
					more = append(more, p)
				}
			}
		}
		ask = more
	}
	q.Partial = len(ask) > 0
	return q, nil
}

func listErr(err error) error {
	if errors.Is(err, errHidden) {
		return errors.New("GitLab does not let the token list projects")
	}
	return err
}

// post asks about several projects in one request, a query each. It only reads.
func (r *Reader) post(ctx context.Context, base, token string, of []project) ([]jobsAnswer, error) {
	type query struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	qs := make([]query, len(of))
	for i, p := range of {
		v := map[string]any{"p": p.path}
		if p.after != "" {
			v["after"] = p.after
		}
		qs[i] = query{queueQuery, v}
	}
	body, err := json.Marshal(qs)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out []jobsAnswer
	if _, err := r.send(req, token, &out); err != nil {
		if errors.Is(err, errHidden) {
			err = errors.New("GitLab does not let the token use GraphQL")
		}
		return nil, err
	}
	if len(out) != len(of) {
		return nil, errors.New("GitLab's answer could not be read")
	}
	for _, a := range out {
		if len(a.Errors) > 0 {
			return nil, errors.New("GitLab answered a question about waiting jobs with an error")
		}
	}
	return out, nil
}

// gid is the number at the end of a GraphQL id such as gid://gitlab/Ci::Build/7.
func gid(s string) int64 {
	n, _ := strconv.ParseInt(s[strings.LastIndexByte(s, '/')+1:], 10, 64)
	return n
}
