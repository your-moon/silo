package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/memo"
)

// mainServer is one with a build cache and skipped steps of two teams.
func mainServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg, err := config.Parse([]byte("build_cache: {dir: "+filepath.Join(t.TempDir(), "bc")+", max_entry: 1MiB}\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), "s3cret", cfg)
	s.Now = func() time.Time { return now }
	if err := s.BuildCache.Store.Put("5", "gradle", strings.Repeat("ab", 16), strings.NewReader("blob"), 4); err != nil {
		t.Fatal(err)
	}
	skip(s, "5", "acme/api", 60)
	skip(s, "6", "zebra/secretive", 120)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func skip(s *Server, project, label string, seconds float64) {
	s.Memo.Store.SetLabel(project, label)
	s.Memo.Store.Count(project, memo.Record{DurationS: seconds}, true)
}

// pageServer has nothing of its own to show and asks from.
func pageServer(t *testing.T, from, fleet string) (*Server, *httptest.Server) {
	t.Helper()
	s, ts := newServer(t)
	s.CacheStatsFrom = from
	s.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(s.FleetPath, []byte(fleet), 0o644); err != nil {
		t.Fatal(err)
	}
	return s, ts
}

func TestCacheStatsAreForwardedAndLimitedToTheTeam(t *testing.T) {
	up, upTS := mainServer(t)
	s, ts := pageServer(t, upTS.URL+"/", "ui_projects: [acme]\n")
	if _, body := get(t, ts, "/api/v1/ui/caches"); !strings.Contains(body, `"BuildCache":null`) {
		t.Fatalf("nothing was asked yet: %.600s", body)
	}
	pull := func() {
		t.Helper()
		if err := s.pullCacheStats(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pull() // the page that was made without them is made again, with the clock standing still
	if _, body := get(t, ts, "/api/v1/ui/caches"); !strings.Contains(body, `"Proto":"gradle","Entries":"1"`) {
		t.Errorf("caches: %.900s", body)
	}
	_, body := get(t, ts, "/api/v1/ui/jobs")
	if !strings.Contains(body, `"Project":"acme/api","Hits":1`) {
		t.Errorf("jobs: %.900s", body)
	}
	for _, page := range []string{"jobs", "insights", "caches", "hosts"} {
		if _, body := get(t, ts, "/api/v1/ui/"+page); strings.Contains(body, "zebra") || strings.Contains(body, "secretive") {
			t.Errorf("%s names another team's project: %.900s", page, body)
		}
	}
	if _, body := get(t, ts, "/api/v1/ui/hosts"); !strings.Contains(body, `"Value":"3 min"`) {
		t.Errorf("the pool's total stays whole: %.900s", body)
	}

	rev := s.upstreamRev.Load()
	if pull(); s.upstreamRev.Load() != rev {
		t.Error("the same numbers are no reason to make the pages again")
	}
	skip(up, "5", "acme/api", 60)
	pull()
	if _, body := get(t, ts, "/api/v1/ui/jobs"); !strings.Contains(body, `"Project":"acme/api","Hits":2`) {
		t.Errorf("newer numbers: %.900s", body)
	}

	// While the main server is away the last numbers stay.
	upTS.Close()
	if err := s.pullCacheStats(context.Background()); err == nil {
		t.Error("nobody answered")
	}
	s.gen.Add(1)
	if code, body := get(t, ts, "/api/v1/ui/jobs"); code != 200 || !strings.Contains(body, `"Project":"acme/api","Hits":2`) {
		t.Errorf("%d %.900s", code, body)
	}
}

func TestCacheStatsAnswer(t *testing.T) {
	_, upTS := mainServer(t)
	code, body := get(t, upTS, "/api/v1/cache-stats")
	var got struct {
		BuildCache []buildcache.ProtoStats `json:"build_cache"`
		Memo       []memo.Stats            `json:"memo"`
	}
	if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil || len(got.BuildCache) != 1 || got.BuildCache[0].Puts != 1 || len(got.Memo) != 2 {
		t.Fatalf("%d %v %s", code, err, body)
	}
	// A server gives its own numbers only: two that ask each other would never forget one.
	s, ts := pageServer(t, upTS.URL, "")
	if err := s.pullCacheStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, ts, "/api/v1/cache-stats"); strings.TrimSpace(body) != `{"build_cache":[],"memo":[]}` {
		t.Errorf("%s", body)
	}
	if resp, err := http.Post(ts.URL+"/api/v1/cache-stats", "application/json", nil); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("read only: %v %v", resp, err)
	}
}

func TestAServersOwnCacheStatsComeFirst(t *testing.T) {
	_, upTS := mainServer(t)
	s, _ := mainServer(t)
	skip(s, "7", "acme/web", 60)
	s.CacheStatsFrom = upTS.URL
	if err := s.pullCacheStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.shownCacheStats(); len(got.Memo) != 3 || len(got.BuildCache) != 1 {
		t.Errorf("%+v", got)
	}
}

func TestABadCacheStatsAnswerChangesNothing(t *testing.T) {
	answer, status := "", 200
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(answer))
	}))
	defer up.Close()
	s, _ := pageServer(t, up.URL, "")
	for _, c := range []struct {
		status int
		answer string
	}{{200, "<html>"}, {200, ""}, {404, `{"memo":[]}`}, {500, "{}"}} {
		status, answer = c.status, c.answer
		if err := s.pullCacheStats(context.Background()); err == nil || s.upstream.Load() != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	s.CacheStatsFrom = "http://bad host"
	if err := s.pullCacheStats(context.Background()); err == nil {
		t.Error("not an address")
	}
}

func TestServeAsksForCacheStats(t *testing.T) {
	_, upTS := mainServer(t)
	s, _ := pageServer(t, upTS.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, []string{"127.0.0.1:0"}) }()
	for end := time.Now().Add(5 * time.Second); s.upstream.Load() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it never asked")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestCacheStatsPerProject(t *testing.T) {
	up, upTS := mainServer(t)
	for _, ns := range []string{"p5", "p5_branch"} {
		if err := up.BuildCache.Store.Put(ns, "go", strings.Repeat("cd", 16), strings.NewReader("blob"), 4); err != nil {
			t.Fatal(err)
		}
	}
	_, body := get(t, upTS, "/api/v1/cache-stats")
	var got cacheStats
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got.BuildCacheProjects {
		names = append(names, p.Namespace+"/"+p.Proto)
	}
	if strings.Join(names, " ") != "5/gradle p5/go p5_branch/go" || got.BuildCacheProjects[1].Bytes != 4 || got.BuildCacheProjects[1].Puts != 1 {
		t.Fatalf("%s", body)
	}

	// A server without a store of its own shows those of the one it asks; one with a store shows its own.
	s, _ := pageServer(t, upTS.URL, "")
	if got := s.shownCacheStats().BuildCacheProjects; got != nil {
		t.Errorf("nothing was asked yet: %+v", got)
	}
	own, _ := mainServer(t)
	own.CacheStatsFrom = upTS.URL
	for srv, want := range map[*Server]int{s: 3, own: 1} {
		if err := srv.pullCacheStats(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := srv.shownCacheStats().BuildCacheProjects; len(got) != want {
			t.Errorf("want %d rows: %+v", want, got)
		}
	}
}
