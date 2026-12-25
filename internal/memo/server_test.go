package memo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var k1 = strings.Repeat("a", 64)
var k2 = strings.Repeat("b", 64)

// fakeGitLab answers GET /api/v4/job and GET /api/v4/projects/:id like GitLab does: a JOB-TOKEN of a
// running job gives its pipeline's project id, any other token 401.
type fakeGitLab struct {
	*httptest.Server
	mu     sync.Mutex
	jobs   map[string]fakeJob // token -> job
	calls  atomic.Int64
	noPath bool // GET /projects/:id refuses the job token (the path is only a label)
}

type fakeJob struct {
	ProjectID int64
	Path      string
	Status    string

	Ref, Default, Source string // branch, the project's default branch, pipeline source; empty: GitLab did not say
}

func newGitLab(t *testing.T, jobs map[string]fakeJob) *fakeGitLab {
	g := &fakeGitLab{jobs: jobs}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/job", func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		g.mu.Lock()
		j, ok := g.jobs[r.Header.Get("JOB-TOKEN")]
		g.mu.Unlock()
		if !ok {
			http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": 1, "status": j.Status, "ref": j.Ref, "pipeline": map[string]any{"project_id": j.ProjectID, "source": j.Source}, "project": map[string]any{"ci_job_token_scope_enabled": false}})
	})
	mux.HandleFunc("GET /api/v4/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		g.calls.Add(1)
		g.mu.Lock()
		defer g.mu.Unlock()
		j, ok := g.jobs[r.Header.Get("JOB-TOKEN")]
		if !ok || g.noPath || fmt.Sprint(j.ProjectID) != r.PathValue("id") {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"path_with_namespace": j.Path, "default_branch": j.Default})
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

type env struct {
	svc *Service
	srv *httptest.Server
	gl  *fakeGitLab
	now time.Time
}

func newEnv(t *testing.T, jobs map[string]fakeJob) *env {
	t.Helper()
	e := &env{gl: newGitLab(t, jobs), now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	e.svc = NewService(filepath.Join(t.TempDir(), "memo"), func() string { return e.gl.URL })
	e.svc.Store.Now = func() time.Time { return e.now }
	e.svc.V.Now = func() time.Time { return e.now }
	mux := http.NewServeMux()
	e.svc.Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(func() { e.srv.Close(); e.svc.V.Wait() }) // a lookup's background check still writes to the store
	return e
}

var (
	jobA = fakeJob{ProjectID: 10, Path: "grp/app", Status: "running"}
	jobB = fakeJob{ProjectID: 20, Path: "grp/other", Status: "running"}
)

func (e *env) do(t *testing.T, method, key, token string, body any) (int, string) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, e.srv.URL+"/api/v1/memo/"+key, rd)
	if token != "" {
		req.Header.Set("JOB-TOKEN", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func rec() map[string]any {
	return map[string]any{"name": "test", "project": "grp/app", "project_id": 10, "host": "ci-1", "job_id": 77, "duration_s": 120.0}
}

func TestServerRoundTripAndProjectIsolation(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tA2": jobA, "tB": jobB})
	if code, _ := e.do(t, "GET", k1, "tA", nil); code != 404 {
		t.Fatalf("empty store: %d", code)
	}
	if code, body := e.do(t, "POST", k1, "tA", rec()); code != 201 {
		t.Fatalf("post: %d %s", code, body)
	}
	code, body := e.do(t, "GET", k1, "tA2", nil) // another job of the same project
	if code != 200 {
		t.Fatalf("same project, other job: %d", code)
	}
	var got Record
	json.Unmarshal([]byte(body), &got)
	if got.Name != "test" || got.Host != "ci-1" || got.JobID != 77 || got.DurationS != 120 || got.Label != "grp/app" {
		t.Errorf("record = %+v", got)
	}
	if code, _ := e.do(t, "GET", k1, "tB", nil); code != 404 {
		t.Errorf("another project read the record: %d", code)
	}
	// B writes the same key: it lands in B's records only.
	rb := rec()
	rb["project"], rb["project_id"] = "grp/other", 20
	if code, _ := e.do(t, "POST", k1, "tB", rb); code != 201 {
		t.Fatalf("B's own write: %d", code)
	}
	_, body = e.do(t, "GET", k1, "tA", nil)
	if strings.Contains(body, "grp/other") {
		t.Errorf("B's write overwrote A's record: %s", body)
	}
}

func TestServerRefusesWritesForAnotherProject(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tB": jobB})
	// B's token, a body that claims A (by id, and by path).
	byID := rec() // project_id 10 = A
	if code, _ := e.do(t, "POST", k1, "tB", byID); code != 403 {
		t.Errorf("B writing as A by id: %d, want 403", code)
	}
	// The id alone is enough to refuse, even when the path in the body is the token's own.
	idOnly := rec()
	idOnly["project"] = "grp/other"
	if code, _ := e.do(t, "POST", k1, "tB", idOnly); code != 403 {
		t.Errorf("B's path but A's id: %d, want 403", code)
	}
	byPath := rec()
	delete(byPath, "project_id")
	if code, _ := e.do(t, "POST", k1, "tB", byPath); code != 403 {
		t.Errorf("B writing as A by path: %d, want 403", code)
	}
	if code, _ := e.do(t, "GET", k1, "tA", nil); code != 404 {
		t.Errorf("a refused write left a record: %d", code)
	}
}

func TestServerTokenHandling(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "done": {ProjectID: 10, Path: "grp/app", Status: "success"}})
	e.do(t, "POST", k1, "tA", rec())
	for _, tok := range []string{"", "nonsense", "done"} {
		if code, _ := e.do(t, "GET", k1, tok, nil); code != 404 {
			t.Errorf("read with token %q: %d, want 404 (a miss)", tok, code)
		}
		if code, _ := e.do(t, "POST", k2, tok, rec()); code != 401 {
			t.Errorf("write with token %q: %d, want 401", tok, code)
		}
	}
	for _, st := range e.svc.Store.AllStats() {
		if st.Project != "p10" || st.Misses != 0 {
			t.Errorf("a request without a valid token touched stats: %+v", st)
		}
	}
	if code, _ := e.do(t, "GET", "../../etc/passwd", "tA", nil); code != 404 {
		t.Errorf("path-like key: %d", code)
	}
	if code, _ := e.do(t, "POST", "short", "tA", rec()); code != 400 {
		t.Errorf("short key on write: %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.svc.Store.Dir, "..", "etc")); err == nil {
		t.Error("a key escaped the store")
	}
}

func TestServerGitLabDownOrUnconfigured(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	e.do(t, "POST", k1, "tA", rec())
	// A new token (not cached) while GitLab is down.
	e.gl.jobs["new"] = jobA
	e.gl.Close()
	if code, _ := e.do(t, "GET", k1, "new", nil); code != 404 {
		t.Errorf("GitLab down, read: %d, want a miss", code)
	}
	if code, _ := e.do(t, "POST", k2, "new", rec()); code != 503 {
		t.Errorf("GitLab down, write: %d, want refused (503)", code)
	}
	// Unconfigured gitlab_url.
	e.svc.V.URL = func() string { return "" }
	if code, _ := e.do(t, "GET", k1, "tA2", nil); code != 404 {
		t.Errorf("no gitlab_url, read: %d", code)
	}
	if code, _ := e.do(t, "POST", k2, "tA2", rec()); code != 503 {
		t.Errorf("no gitlab_url, write: %d", code)
	}
}

func TestVerifierCachesForTheJobsLifetime(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	for i := 0; i < 5; i++ {
		e.do(t, "GET", k1, "tA", nil)
	}
	first := e.gl.calls.Load()
	if first != 2 { // /job and /projects/10 once
		t.Fatalf("GitLab called %d times for 5 reads, want 2", first)
	}
	e.now = e.now.Add(TokenTTL - time.Minute)
	e.do(t, "GET", k1, "tA", nil)
	if e.gl.calls.Load() != first {
		t.Error("verified inside the TTL: GitLab must not be asked again")
	}
	e.now = e.now.Add(2 * time.Minute)
	e.do(t, "GET", k1, "tA", nil)
	if e.gl.calls.Load() == first {
		t.Error("past the TTL: the token must be verified again")
	}
	// A revoked token stops working after the TTL.
	e.gl.mu.Lock()
	delete(e.gl.jobs, "tA")
	e.gl.mu.Unlock()
	e.do(t, "POST", k1, "tA", rec())
	e.now = e.now.Add(2 * time.Hour)
	if code, _ := e.do(t, "POST", k2, "tA", rec()); code != 401 {
		t.Errorf("revoked token after TTL: %d", code)
	}
}

func TestVerifierPathIsOnlyALabel(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	e.gl.noPath = true // GitLab will not tell the path to a job token
	r := rec()
	r["project"] = "grp/app"
	if code, body := e.do(t, "POST", k1, "tA", r); code != 201 {
		t.Fatalf("write without a path from GitLab: %d %s", code, body)
	}
	if code, _ := e.do(t, "GET", k1, "tA", nil); code != 200 {
		t.Errorf("read: %d", code)
	}
	st := e.svc.Store.AllStats()
	if len(st) != 1 || st[0].Label != "grp/app" {
		t.Errorf("stats = %+v", st)
	}
}

func TestServerStats(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tB": jobB})
	e.do(t, "GET", k1, "tA", nil) // miss
	e.do(t, "POST", k1, "tA", rec())
	e.now = e.now.Add(time.Minute)
	e.do(t, "GET", k1, "tA", nil) // hit, 120 s saved
	e.do(t, "GET", k1, "tA", nil) // hit
	e.do(t, "GET", k2, "tA", nil) // miss
	e.do(t, "GET", k1, "tB", nil) // miss for B
	got := map[string]Stats{}
	for _, s := range e.svc.Store.AllStats() {
		got[s.Label] = s
	}
	a, b := got["grp/app"], got["grp/other"]
	if a.Hits != 2 || a.Misses != 2 || a.SavedS != 240 || !a.LastHit.Equal(e.now) {
		t.Errorf("A stats = %+v", a)
	}
	if b.Hits != 0 || b.Misses != 1 {
		t.Errorf("B stats = %+v", b)
	}
	// Stats survive a restart.
	again := NewStore(e.svc.Store.Dir)
	again.Now = e.svc.Store.Now
	var back Stats
	for _, s := range again.AllStats() {
		if s.Label == "grp/app" {
			back = s
		}
	}
	if back.Hits != 2 || back.SavedS != 240 {
		t.Errorf("after restart = %+v", back)
	}
}

func TestVerifyDirect(t *testing.T) {
	gl := newGitLab(t, map[string]fakeJob{"tA": jobA})
	v := NewVerifier(func() string { return gl.URL + "/" }) // trailing slash tolerated
	p, err := v.Verify(context.Background(), "tA")
	if err != nil || p.ID != 10 || p.Label != "grp/app" || p.Ident() != "p10" {
		t.Fatalf("Verify = %+v, %v", p, err)
	}
}

func TestProjectBranchIsolationRules(t *testing.T) {
	cases := []struct {
		name        string
		p           Project
		wantPrimary bool
		wantWrite   string
		wantReads   []string
	}{
		{"unknown ref/default defaults primary", Project{ID: 5}, true, "p5", []string{"p5"}},
		{"default branch push", Project{ID: 5, Ref: "main", DefaultBranch: "main", PipelineSource: "push"}, true, "p5", []string{"p5"}},
		{"tag build", Project{ID: 5, Ref: "v1.0.0", DefaultBranch: "main", Tag: true, PipelineSource: "push"}, true, "p5", []string{"p5"}},
		{"feature branch push", Project{ID: 5, Ref: "feat/abc", DefaultBranch: "main", PipelineSource: "push"}, false, "p5_branch", []string{"p5_branch", "p5"}},
		{"merge request pipeline", Project{ID: 5, Ref: "main", DefaultBranch: "main", PipelineSource: "merge_request_event"}, false, "p5_branch", []string{"p5_branch", "p5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.IsPrimary(); got != tc.wantPrimary {
				t.Errorf("IsPrimary() = %v, want %v", got, tc.wantPrimary)
			}
			if got := tc.p.WriteIdent(); got != tc.wantWrite {
				t.Errorf("WriteIdent() = %q, want %q", got, tc.wantWrite)
			}
			reads := tc.p.ReadIdents()
			if strings.Join(reads, ",") != strings.Join(tc.wantReads, ",") {
				t.Errorf("ReadIdents() = %v, want %v", reads, tc.wantReads)
			}
		})
	}
}
