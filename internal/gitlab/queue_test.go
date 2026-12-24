package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type asked struct {
	Query     string
	Variables map[string]string
}

// waitingFake answers the project list and the multiplexed job questions. answer gives the "jobs" of one project.
type waitingFake struct {
	*httptest.Server
	list, posts int
	seen        []asked
	status      int
	since       string
}

func queueReader(t *testing.T, projects int, answer func(q asked) string) (*Reader, *waitingFake) {
	t.Helper()
	f := &waitingFake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "s3cret" {
			w.WriteHeader(401)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		switch r.URL.Path {
		case "/api/v4/projects":
			f.list++
			f.since = r.URL.Query().Get("last_activity_after")
			var out []string
			for i := 1; i <= projects; i++ {
				out = append(out, fmt.Sprintf(`{"id":%d,"path_with_namespace":"acme/p%d"}`, i, i))
			}
			if projects > maxProjects {
				w.Header().Set("X-Next-Page", "2")
			}
			fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
		case "/api/graphql":
			f.posts++
			var qs []asked
			b, _ := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || json.Unmarshal(b, &qs) != nil || len(qs) > batch {
				w.WriteHeader(400)
				return
			}
			var out []string
			for _, q := range qs {
				if !strings.HasPrefix(q.Query, "query") || strings.Contains(q.Query, "mutation") {
					t.Errorf("not a read: %s", q.Query)
				}
				f.seen = append(f.seen, q)
				out = append(out, answer(q))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	r := New(filepath.Join(t.TempDir(), "gitlab.json"))
	r.Base = func() string { return f.URL }
	r.Token = func() (string, error) { return "s3cret", nil }
	r.Now = func() time.Time { return now }
	return r, f
}

func jobsOf(more bool, nodes ...string) string {
	return fmt.Sprintf(`{"data":{"project":{"jobs":{"nodes":[%s],"pageInfo":{"hasNextPage":%v,"endCursor":"c1"}}}}}`, strings.Join(nodes, ","), more)
}

func node(id int, stuck bool) string {
	return fmt.Sprintf(`{"id":"gid://gitlab/Ci::Build/%d","name":"lint","stuck":%v,"tags":["light"],"queuedAt":"2026-12-23T10:00:00Z",`+
		`"pipeline":{"id":"gid://gitlab/Ci::Pipeline/50","ref":"main","user":{"name":"Ana Example"},"mergeRequest":{"iid":"12","title":"Login error on top"}}}`, id, stuck)
}

func TestTheWaitingJobsAreAskedInBatches(t *testing.T) {
	r, f := queueReader(t, 10, func(q asked) string {
		if q.Variables["p"] == "acme/p9" {
			return jobsOf(false, node(1, true))
		}
		return jobsOf(false)
	})
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	q, e := r.Waiting()
	if e != "" || !q.At.Equal(now) || q.Partial || q.Capped || len(q.Jobs) != 1 {
		t.Fatalf("%q %+v", e, q)
	}
	j := q.Jobs[0]
	if j.ProjectID != 9 || j.Project != "acme/p9" || j.PipelineID != 50 || j.JobID != 1 || !j.Stuck || j.Name != "lint" || len(j.Tags) != 1 ||
		j.By != "Ana Example" || j.Ref != "main" || j.MR == nil || j.MR.IID != 12 || j.Since.IsZero() {
		t.Errorf("%+v", j)
	}
	if f.posts != 2 || len(f.seen) != 10 {
		t.Errorf("%d requests for %d projects", f.posts, len(f.seen))
	}
	if f.since == "" {
		t.Error("every project of the instance would be listed")
	}
}

func TestTheQuestionsAboutWaitingJobsAreBounded(t *testing.T) {
	id := 0
	r, f := queueReader(t, maxProjects+20, func(q asked) string {
		if q.Variables["p"] != "acme/p1" {
			return jobsOf(false)
		}
		id++
		if (id > 1) != (q.Variables["after"] == "c1") {
			t.Errorf("page %d asked after %q", id, q.Variables["after"])
		}
		return jobsOf(true, node(id, false)) // it never ends
	})
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	q, _ := r.Waiting()
	if !q.Partial || !q.Capped || len(q.Jobs) != jobPages || id != jobPages || len(f.seen) != maxProjects+jobPages-1 {
		t.Errorf("partial %v, capped %v, %d jobs, %d pages, %d questions", q.Partial, q.Capped, len(q.Jobs), id, len(f.seen))
	}
}

// A job stuck for days must not drop off the list because its project has been quiet since.
func TestAProjectWithAJobWaitingIsAskedAgain(t *testing.T) {
	r, f := queueReader(t, 0, func(asked) string { return jobsOf(false, node(1, true)) })
	r.queue = Queue{Jobs: []Pending{{ProjectID: 9, Project: "acme/quiet"}}}
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q, _ := r.Waiting(); len(f.seen) != 1 || f.seen[0].Variables["p"] != "acme/quiet" || len(q.Jobs) != 1 || q.Jobs[0].ProjectID != 9 {
		t.Errorf("%+v %+v", f.seen, q)
	}
}

func TestNothingIsAskedWithoutAToken(t *testing.T) {
	r, f := queueReader(t, 1, func(asked) string { return jobsOf(false) })
	for _, token := range []func() (string, error){
		func() (string, error) { return "", nil },
		func() (string, error) { return "", fmt.Errorf("open /etc/silo/gitlab-token: no such file") },
	} {
		r.Token = token
		if err := r.QueueRound(context.Background()); err == nil {
			t.Error("no error")
		}
		if _, e := r.Waiting(); e != "the GitLab token cannot be read" {
			t.Errorf("%q", e)
		}
	}
	if f.list+f.posts != 0 {
		t.Errorf("asked %d times", f.list+f.posts)
	}
	if q, e := (*Reader)(nil).Waiting(); e != "" || !q.At.IsZero() {
		t.Error("no reader knows nothing")
	}
}

func TestAnErrorKeepsTheLastAnswer(t *testing.T) {
	bad := ""
	r, f := queueReader(t, 1, func(asked) string {
		if bad != "" {
			return bad
		}
		return jobsOf(false, node(1, false))
	})
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	for say, set := range map[string]func(){
		"GitLab answered 502":                                         func() { f.status = 502 },
		"GitLab refused the token (401)":                              func() { f.status = 401 },
		"GitLab does not let the token list projects":                 func() { f.status = 403 },
		"GitLab answered a question about waiting jobs with an error": func() { bad = `{"errors":[{"message":"too complex"}]}` },
	} {
		f.status, bad = 0, ""
		set()
		if err := r.QueueRound(context.Background()); err == nil {
			t.Errorf("%s: no error", say)
		}
		if q, e := r.Waiting(); e != say || len(q.Jobs) != 1 || strings.Contains(e, "s3cret") {
			t.Errorf("want %q, got %q with %d jobs", say, e, len(q.Jobs))
		}
	}
	// A project whose jobs the token may not see is not an error.
	f.status, bad = 0, `{"data":{"project":null}}`
	if err := r.QueueRound(context.Background()); err != nil {
		t.Error(err)
	}
}
