package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

// overlapping is a server whose runners took a job of pipeline 50, a push, while GitLab also runs 51 for the merge
// request of the same commit. Project 3 has a job waiting, but none of its jobs ever ran here.
func overlapping(t *testing.T) (srv *Server, set func(string), asked func(part string) int) {
	t.Helper()
	var mu sync.Mutex
	var log []string
	item := func(id int, source, ref string) string {
		return fmt.Sprintf(`{"id":%d,"tag":false,"source":%q,"ref":%q,"sha":"aaa","status":"running","created_at":"2026-12-05T11:50:00Z"}`, id, source, ref)
	}
	push, mr := item(50, "push", "login"), item(51, "merge_request_event", "refs/merge-requests/12/head")
	say := map[string]string{
		"/api/v4/projects":                                         `[{"id":2,"path_with_namespace":"acme/api"},{"id":3,"path_with_namespace":"acme/elsewhere"}]`,
		"/api/graphql":                                             `{"data":{"project":{"jobs":{"nodes":[{"id":"gid://gitlab/Ci::Build/90","name":"unit","queuedAt":"2026-12-05T11:59:00Z","pipeline":{"id":"gid://gitlab/Ci::Pipeline/70","ref":"x"}}]}}}}`,
		"/api/v4/projects/2":                                       `{"default_branch":"main"}`,
		"/api/v4/projects/2/pipelines":                             "[" + mr + "," + push + "]",
		"/api/v4/projects/2/pipelines/40":                          `{"status":"success","ref":"main","sha":"old"}`,
		"/api/v4/projects/2/pipelines/40/jobs":                     `[{"id":1,"name":"unit","status":"success"}]`,
		"/api/v4/projects/2/pipelines/50":                          push,
		"/api/v4/projects/2/pipelines/51":                          mr,
		"/api/v4/projects/2/pipelines/50/jobs":                     `[{"id":2,"name":"lint","status":"success"},{"id":5,"name":"unit","status":"pending"}]`,
		"/api/v4/projects/2/pipelines/50/bridges":                  `[]`,
		"/api/v4/projects/2/merge_requests/12":                     `{"iid":12,"state":"opened","source_branch":"login"}`,
		"/api/v4/projects/2/pipelines/50/cancel":                   `{"status":"canceled"}`,
		"/api/v4/projects/2/repository/commits/aaa/merge_requests": `[]`,
		"/api/v4/projects/2/repository/commits/old/merge_requests": `[]`,
	}
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		log = append(log, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if a, ok := say[r.URL.Path]; ok {
			w.Write([]byte(a))
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(gl.Close)
	srv, ts := newServer(t)
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	set = func(text string) {
		t.Helper()
		if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"+text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	set("")
	job := func(id, pipeline int64, ended time.Duration) jobs.Job {
		return jobs.Job{ID: id, PipelineID: pipeline, ProjectID: 2, Project: "acme/api", Status: "success", RunnerName: "big", Runner: "r1", DurationS: 240, Slots: 1, Time: now.Add(-ended)}
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Jobs = []jobs.Job{job(1, 40, time.Hour), job(2, 50, 2*time.Minute)}
	}))
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	for _, ask := range []func(context.Context) error{srv.GitLab.Round, srv.GitLab.QueueRound} {
		if err := ask(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return srv, set, func(part string) int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, l := range log {
			if strings.Contains(l, part) {
				n++
			}
		}
		return n
	}
}

func TestAutoCancelFollowsTheFleetFile(t *testing.T) {
	srv, set, asked := overlapping(t)
	round := func() {
		t.Helper()
		if err := srv.autoCancelRound(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	all := asked("")
	round()
	if s := srv.AutoCancelStats(); asked("") != all || s.Mode != "off" {
		t.Fatalf("off, and yet asked: %+v", s)
	}

	set("auto_cancel: {mode: observe}\n")
	round()
	s := srv.AutoCancelStats()
	// The unit job took 240 s when it last passed.
	if s.Mode != "observe" || s.WouldCancel != 1 || s.Canceled != 0 || s.SavedS != 240 || len(s.Recent) != 1 || s.Recent[0].Project != "acme/api" || asked("POST /api/v4/") != 0 {
		t.Fatalf("%+v", s)
	}

	// A file that is refused cancels nothing, though the last good one says auto.
	set("auto_cancel: {mode: auto}\n")
	if m := srv.AutoCancelStats().Mode; m != "auto" {
		t.Errorf("the change shows at once: %q", m)
	}
	set("auto_cancel: {mode: none}\n")
	all = asked("")
	round()
	if s := srv.AutoCancelStats(); s.Mode != "off" || !strings.Contains(s.LastError, "refused") || asked("") != all {
		t.Errorf("%+v", s)
	}

	set("auto_cancel: {mode: auto, protect_branches: [log*]}\n")
	round()
	if n := asked("/cancel"); n != 0 {
		t.Errorf("a protected branch: %d cancels", n)
	}
	srv.Now = func() time.Time { return now.Add(6 * time.Minute) }
	set("auto_cancel: {mode: auto}\n")
	round()
	round()
	if s := srv.AutoCancelStats(); s.Canceled != 1 || s.LastError != "" || asked("POST /api/v4/projects/2/pipelines/50/cancel") != 1 || asked("/cancel") != 1 {
		t.Errorf("%+v", s)
	}
	if asked("/projects/3") != 0 {
		t.Error("a project whose jobs never ran on these runners was looked at")
	}
}

func TestAWaitingJobMakesItsProjectBusy(t *testing.T) {
	srv, _, _ := overlapping(t)
	if got := srv.busyProjects(); len(got) != 1 || got[0] != (gitlab.Project{ID: 2, Path: "acme/api"}) {
		t.Errorf("busy for two reasons, listed once: %+v", got)
	}
	// Nothing is known about its pipelines now, only that a job of it waits.
	if err := os.Remove(filepath.Join(srv.Data, "gitlab.json")); err != nil {
		t.Fatal(err)
	}
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	srv.gen.Add(1)
	if got := srv.openProjects(); len(got) != 0 || len(srv.busyProjects()) != 0 {
		t.Fatalf("%+v", got)
	}
	if err := srv.GitLab.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := srv.busyProjects(); len(got) != 1 || got[0].ID != 2 {
		t.Errorf("%+v", got)
	}
}

func TestAutoCancelWithoutAGitLabToken(t *testing.T) {
	srv, _ := newServer(t)
	if s := srv.AutoCancelStats(); s.Mode != "off" || s.LastError != "" {
		t.Errorf("%+v", s)
	}
	srv.AutoCancel(context.Background()) // returns
}

func TestAutoCancelEndsWithTheServer(t *testing.T) {
	srv, _, _ := overlapping(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.AutoCancel(ctx); close(done) }()
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
}

func TestWave3Integration(t *testing.T) {
	// 1. pool.New wires BuildCache.Store.MaxSize from config.
	cfg := config.Default()
	cfg.BuildCache = &config.BuildCache{Dir: filepath.Join(t.TempDir(), "bc"), MaxSize: "4MiB"}
	bcSrv := New(t.TempDir(), "tok", cfg)
	if bcSrv.BuildCache == nil || bcSrv.BuildCache.Store.MaxSize != 4<<20 {
		t.Fatalf("MaxSize = %d, want %d", bcSrv.BuildCache.Store.MaxSize, 4<<20)
	}

	// 2. Pressure endpoint is routed, insights shows AutoCancel (and respects ui_projects),
	//    caches shows BuildCacheProjects (and respects ui_projects), and metrics exposes autocancel.
	srv, set, _ := overlapping(t)
	srv.BuildCache = buildcache.NewService(filepath.Join(t.TempDir(), "bc"), 1<<20, srv.Memo.V)
	if err := srv.BuildCache.Store.Put("p2", "go", "aaaaaaaaaaaaaaaa", strings.NewReader("payload"), int64(len("payload"))); err != nil {
		t.Fatal(err)
	}
	if err := srv.BuildCache.Store.Put("p99", "go", "bbbbbbbbbbbbbbbb", strings.NewReader("secret"), int64(len("secret"))); err != nil {
		t.Fatal(err)
	}
	set("auto_cancel: {mode: observe}\n")
	if err := srv.autoCancelRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// GET /api/v1/pressure -> 200 JSON
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/pressure", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hosts"`) {
		t.Fatalf("GET /api/v1/pressure: %d %s", rec.Code, rec.Body.String())
	}

	// GET /api/v1/ui/insights -> AutoCancel populated with Recent
	srv.gen.Add(1)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/ui/insights", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("insights: %d", rec.Code)
	}
	var ins struct {
		AutoCancel *struct {
			Mode        string
			WouldCancel int
			Recent      []struct{ Project string }
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ins); err != nil {
		t.Fatal(err)
	}
	if ins.AutoCancel == nil || ins.AutoCancel.Mode != "observe" || ins.AutoCancel.WouldCancel != 1 || len(ins.AutoCancel.Recent) != 1 || ins.AutoCancel.Recent[0].Project != "acme/api" {
		t.Fatalf("unexpected AutoCancel on /api/v1/ui/insights: %+v", ins.AutoCancel)
	}

	// GET /metrics -> silo_autocancel_would_cancel_total
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), `silo_autocancel_would_cancel_total{mode="observe"} 1`) {
		t.Fatalf("missing autocancel metric:\n%s", rec.Body.String())
	}

	// GET /api/v1/ui/caches -> both projects before ui_projects
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/ui/caches", nil))
	var cp struct {
		BuildCacheProjects []struct{ Project string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cp); err != nil {
		t.Fatal(err)
	}
	if len(cp.BuildCacheProjects) != 2 {
		t.Fatalf("expected 2 BuildCacheProjects, got %+v", cp.BuildCacheProjects)
	}

	// Under ui_projects excluding acme/api (and p99), neither AutoCancel.Recent nor BuildCacheProjects leaks acme/api or p99.
	set("auto_cancel: {mode: observe}\nui_projects: [other]\n")
	srv.gen.Add(1)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/ui/insights", nil))
	ins.AutoCancel = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &ins); err != nil {
		t.Fatal(err)
	}
	if ins.AutoCancel == nil || len(ins.AutoCancel.Recent) != 0 {
		t.Fatalf("ui_projects leaked AutoCancel.Recent: %+v", ins.AutoCancel)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/ui/caches", nil))
	cp.BuildCacheProjects = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &cp); err != nil {
		t.Fatal(err)
	}
	if len(cp.BuildCacheProjects) != 0 {
		t.Fatalf("ui_projects leaked BuildCacheProjects: %+v", cp.BuildCacheProjects)
	}
}
