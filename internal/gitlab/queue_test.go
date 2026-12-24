package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type asked struct {
	Query     string
	Variables map[string]string
}

// waitingFake answers the project list and the job questions. Like GitLab it names the jobs of one project per request,
// however the request puts more of them.
type waitingFake struct {
	*httptest.Server
	mu          sync.Mutex
	projects    int // acme/p1 is the most recently active
	answer      func(q asked) (int, string)
	lists       int
	posts       []asked
	listStatus  int
	since       string
	flying, top int
	clock       time.Time
}

func queueReader(t *testing.T, projects int, answer func(q asked) string) (*Reader, *waitingFake) {
	t.Helper()
	f := &waitingFake{projects: projects, clock: now}
	f.answer = func(q asked) (int, string) { return 200, answer(q) }
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "s3cret" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/v4/projects":
			f.mu.Lock()
			defer f.mu.Unlock()
			f.lists++
			f.since = r.URL.Query().Get("last_activity_after")
			if f.listStatus != 0 {
				w.WriteHeader(f.listStatus)
				return
			}
			var out []string
			for i := 1; i <= min(f.projects, maxProjects); i++ {
				out = append(out, fmt.Sprintf(`{"id":%d,"path_with_namespace":"acme/p%d"}`, i, i))
			}
			if f.projects > maxProjects {
				w.Header().Set("X-Next-Page", "2")
			}
			fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
		case "/api/graphql":
			b, _ := io.ReadAll(r.Body)
			var qs []asked
			list := json.Unmarshal(b, &qs) == nil
			if !list {
				qs = make([]asked, 1)
				if json.Unmarshal(b, &qs[0]) != nil {
					w.WriteHeader(400)
					return
				}
			}
			f.mu.Lock()
			f.flying++
			f.top = max(f.top, f.flying)
			f.mu.Unlock()
			time.Sleep(2 * time.Millisecond) // long enough for requests to overlap
			f.mu.Lock()
			defer f.mu.Unlock()
			f.flying--
			var out []string
			status := 200
			for i, q := range qs {
				if !strings.HasPrefix(q.Query, "query") || strings.Contains(q.Query, "mutation") {
					t.Errorf("not a read: %s", q.Query)
				}
				if i > 0 || strings.Count(q.Query, "jobs(") > 1 {
					out = append(out, `{"errors":[{"message":"\"jobs\" field can be requested only for 1 Project(s) at a time."}],"data":{"project":{"jobs":null}}}`)
					continue
				}
				f.posts = append(f.posts, q)
				var a string
				status, a = f.answer(q)
				out = append(out, a)
			}
			w.WriteHeader(status)
			if list {
				fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
			} else {
				io.WriteString(w, out[0])
			}
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	r := New(filepath.Join(t.TempDir(), "gitlab.json"))
	r.Base = func() string { return f.URL }
	r.Token = func() (string, error) { return "s3cret", nil }
	r.Now = func() time.Time { return f.clock }
	return r, f
}

// round moves the clock on, asks, and gives the projects that were asked about.
func (f *waitingFake) round(t *testing.T, r *Reader, later time.Duration) []string {
	t.Helper()
	f.clock = f.clock.Add(later)
	n := len(f.posts)
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, q := range f.posts[n:] {
		out = append(out, q.Variables["p"])
	}
	return out
}

func jobsOf(more bool, nodes ...string) string {
	return fmt.Sprintf(`{"data":{"project":{"jobs":{"nodes":[%s],"pageInfo":{"hasNextPage":%v,"endCursor":"c1"}}}}}`, strings.Join(nodes, ","), more)
}

func node(id int, stuck bool) string {
	return fmt.Sprintf(`{"id":"gid://gitlab/Ci::Build/%d","name":"lint","stuck":%v,"tags":["light"],"queuedAt":"2026-12-23T10:00:00Z",`+
		`"pipeline":{"id":"gid://gitlab/Ci::Pipeline/50","ref":"main","user":{"name":"Ana Example"},"mergeRequest":{"iid":"12","title":"Login error on top"}}}`, id, stuck)
}

func TestEveryProjectIsAskedAboutInItsOwnRequest(t *testing.T) {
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
	if e != "" || !q.At.Equal(now) || !q.Heard.Equal(now) || q.Partial || q.Capped || len(q.Jobs) != 1 {
		t.Fatalf("%q %+v", e, q)
	}
	j := q.Jobs[0]
	if j.ProjectID != 9 || j.Project != "acme/p9" || j.PipelineID != 50 || j.JobID != 1 || !j.Stuck || j.Name != "lint" || len(j.Tags) != 1 ||
		j.By != "Ana Example" || j.Ref != "main" || j.MR == nil || j.MR.IID != 12 || j.Since.IsZero() {
		t.Errorf("%+v", j)
	}
	if len(f.posts) != 10 || f.since == "" {
		t.Errorf("%d requests, listed since %q", len(f.posts), f.since)
	}
}

func TestProjectsTakeTurns(t *testing.T) {
	r, f := queueReader(t, 93, func(q asked) string {
		if q.Variables["p"] == "acme/p90" {
			return jobsOf(false, node(1, true))
		}
		return jobsOf(false)
	})
	r.Open = func() []Project { return []Project{{200, "acme/running"}} } // not on GitLab's list of the active
	if n := len(f.round(t, r, 0)); n != 94 {
		t.Fatalf("a start asks all of them once: %d", n)
	}
	if f.top < 2 || f.top > 4 {
		t.Errorf("%d at the same time", f.top)
	}
	seen := map[string]int{}
	var first []string
	for i := range 5 { // about two minutes
		got := f.round(t, r, queueEvery)
		if len(got) != perQueueRound || !slices.Contains(got, "acme/p90") || !slices.Contains(got, "acme/running") {
			t.Fatalf("round %d asked %d: %v", i, len(got), got)
		}
		if i == 0 {
			first = got
		}
		for _, p := range got {
			seen[p]++
		}
	}
	if len(seen) != 94 {
		t.Errorf("%d of 94 asked within five rounds", len(seen))
	}
	for _, p := range []string{"acme/p1", "acme/p28"} {
		if !slices.Contains(first, p) {
			t.Errorf("the most recently active go first: %s is not in %v", p, first)
		}
	}
	if slices.Contains(first, "acme/p29") {
		t.Errorf("%v", first)
	}
}

// However many are busy, the quiet ones still get their turn.
func TestBusyProjectsLeaveRoomForTheOthers(t *testing.T) {
	r, f := queueReader(t, 60, func(q asked) string { return jobsOf(false) })
	r.Open = func() []Project {
		var out []Project
		for i := 1; i <= 40; i++ {
			out = append(out, Project{int64(i), fmt.Sprintf("acme/p%d", i)})
		}
		return out
	}
	f.round(t, r, 0)
	quiet := 0
	got := f.round(t, r, queueEvery)
	for _, p := range got {
		var n int
		fmt.Sscanf(p, "acme/p%d", &n)
		if n > 40 {
			quiet++
		}
	}
	if len(got) != perQueueRound || quiet != minTurns {
		t.Errorf("%d asked, %d of them quiet", len(got), quiet)
	}
}

func TestOneFailingProjectKeepsItsAnswerForAWhile(t *testing.T) {
	broken := false
	r, f := queueReader(t, 2, func(q asked) string {
		if q.Variables["p"] == "acme/p1" {
			if broken {
				return `{"errors":[{"message":"Internal server error."}]}`
			}
			return jobsOf(false, node(1, false))
		}
		return jobsOf(false, node(2, false))
	})
	f.round(t, r, 0)
	broken = true
	f.round(t, r, time.Minute) // no error: the other project answered
	q, e := r.Waiting()
	if len(q.Jobs) != 2 || !q.At.Equal(now) || !q.Heard.Equal(now.Add(time.Minute)) {
		t.Errorf("%+v", q)
	}
	if e != "GitLab refused the question about waiting jobs: Internal server error" {
		t.Errorf("%q", e)
	}
	f.round(t, r, keepAnswer)
	if q, _ := r.Waiting(); len(q.Jobs) != 1 || q.Jobs[0].JobID != 2 || !q.At.Equal(q.Heard) {
		t.Errorf("an answer older than %v is not what waits now: %+v", keepAnswer, q)
	}
}

func TestWithNothingWaitingTheTimeIsThatOfTheLastRound(t *testing.T) {
	r, f := queueReader(t, 2, func(asked) string { return jobsOf(false) })
	f.round(t, r, 0)
	f.round(t, r, time.Minute)
	if q, _ := r.Waiting(); !q.At.Equal(now.Add(time.Minute)) {
		t.Errorf("%v", q.At)
	}
	f.projects = 0
	f.round(t, r, time.Minute)
	if q, _ := r.Waiting(); !q.Heard.Equal(now.Add(2 * time.Minute)) {
		t.Errorf("an empty list is an answer too: %v", q.Heard)
	}
}

// A job stuck for days must not drop off the list because its project has been quiet since.
func TestAProjectWithAJobWaitingIsNotForgotten(t *testing.T) {
	r, f := queueReader(t, 1, func(asked) string { return jobsOf(false, node(1, true)) })
	f.round(t, r, 0)
	f.projects = 0
	for range 3 {
		if got := f.round(t, r, queueEvery); len(got) != 1 {
			t.Fatalf("%v", got)
		}
	}
	if q, _ := r.Waiting(); len(q.Jobs) != 1 {
		t.Errorf("%+v", q)
	}
}

func TestTheQuestionsAboutWaitingJobsAreBounded(t *testing.T) {
	id := 0
	var mu sync.Mutex
	r, f := queueReader(t, maxProjects+20, func(q asked) string {
		if q.Variables["p"] != "acme/p1" {
			return jobsOf(false)
		}
		mu.Lock()
		defer mu.Unlock()
		id++
		if (id > 1) != (q.Variables["after"] == "c1") {
			t.Errorf("page %d asked after %q", id, q.Variables["after"])
		}
		return jobsOf(true, node(id, false)) // it never ends
	})
	f.round(t, r, 0)
	q, _ := r.Waiting()
	if !q.Partial || !q.Capped || len(q.Jobs) != jobPages || id != jobPages || len(f.posts) != maxProjects+jobPages-1 {
		t.Errorf("partial %v, capped %v, %d jobs, %d pages, %d questions", q.Partial, q.Capped, len(q.Jobs), id, len(f.posts))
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
	if f.lists+len(f.posts) != 0 {
		t.Errorf("asked %d times", f.lists+len(f.posts))
	}
	if q, e := (*Reader)(nil).Waiting(); e != "" || !q.Heard.IsZero() {
		t.Error("no reader knows nothing")
	}
}

func TestWhenNothingAnswersTheLastAnswerStaysAndSaysWhy(t *testing.T) {
	r, f := queueReader(t, 1, func(asked) string { return jobsOf(false, node(1, false)) })
	f.round(t, r, 0)
	fail := func(say string) {
		t.Helper()
		f.clock = f.clock.Add(time.Second)
		if err := r.QueueRound(context.Background()); err == nil {
			t.Errorf("%s: no error", say)
		}
		if q, e := r.Waiting(); e != say || len(q.Jobs) != 1 || !q.Heard.Equal(now) {
			t.Errorf("want %q, got %q with %d jobs, heard %v", say, e, len(q.Jobs), q.Heard)
		}
	}
	long := strings.Repeat("very ", 60)
	for say, a := range map[string]struct {
		status int
		body   string
	}{
		"GitLab answered 502":                                      {502, `<html>bad gateway</html>`},
		"GitLab answered 429: Retry later":                         {429, `{"message":"Retry later"}`},
		"GitLab refused the token (401): Token is expired":         {401, `{"error":"invalid_token","error_description":"Token is expired."}`},
		"GitLab does not let the token use GraphQL: 403 Forbidden": {403, `{"errors":[{"message":"403 Forbidden"}]}`},
		"GitLab refused the question about waiting jobs: no … and … at https://gitlab.example.com/x for …": {200,
			`{"errors":[{"message":"no s3cret and glpat-abcdefgh12345678\nat https://gitlab.example.com/x?private_token=abc&y=1 for s3cret"}]}`},
		"GitLab refused the question about waiting jobs: " + long[:maxSaid-1] + "…": {200, `{"errors":[{"message":"` + long + `"}]}`},
	} {
		f.answer = func(asked) (int, string) { return a.status, a.body }
		fail(say)
	}
	f.answer = func(asked) (int, string) { return 200, jobsOf(false) }
	// The list failing alone is said, and the projects already known are still asked.
	f.listStatus = 502
	n := len(f.posts)
	if err := r.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, e := r.Waiting(); e != "GitLab answered 502" || len(f.posts) != n+1 {
		t.Errorf("%q, %d asked", e, len(f.posts)-n)
	}
	// A project whose jobs the token may not see is not an error.
	f.listStatus = 0
	f.answer = func(asked) (int, string) { return 200, `{"data":{"project":null}}` }
	f.round(t, r, time.Second)
	if _, e := r.Waiting(); e != "" {
		t.Errorf("%q", e)
	}
}
