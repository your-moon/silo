package pool

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
)

func TestMetricsEndpoint(t *testing.T) {
	bcDir := filepath.Join(t.TempDir(), "bc")
	cfg, err := config.Parse([]byte("build_cache: {dir: "+bcDir+", max_entry: 1MiB}\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Budgets = []config.Budget{{Owner: "team-b", Bytes: 5 << 30, Enforce: true}}

	s := New(t.TempDir(), "s3cret", cfg)
	s.Now = func() time.Time { return now }
	s.Version = `0.2.0-"dev"`
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Seed a host snapshot with DB status, last apply, and PSI reading.
	s.Now = func() time.Time { return now.Add(-5 * time.Minute) }
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", 0, func(sn *scan.Snapshot) {
		sn.Time = s.Now()
		sn.LastApply = &scan.LastApply{Time: s.Now(), FreedBytes: 4 << 30, Done: 3, Failed: 1}
		sn.DB = &scan.DBStatus{
			Time:      s.Now(),
			Running:   true,
			TmpfsCap:  4 << 30,
			Used:      512 << 20,
			Templates: []scan.DBTemplate{{Name: "tpl_abc", Key: "abc"}},
			Leases:    []scan.DBLease{{Name: "lease_abc_0"}, {Name: "lease_abc_1"}},
			Hits:      19,
			Builds:    2,
		}
	}))
	s.Now = func() time.Time { return now }
	s.mu.Lock()
	s.psi["ci-1"] = topo.Sample{Full: 12.5, At: now.Add(-30 * time.Second)}
	s.mu.Unlock()

	// Seed build cache stats directly.
	_ = s.BuildCache.Store.Put("p1", "go", strings.Repeat("a", 32), strings.NewReader("payload"), 7)
	f, _, _ := s.BuildCache.Store.Open("p1", "go", strings.Repeat("a", 32))
	if f != nil {
		f.Close()
	}

	resp, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	_, body := get(t, ts, "/metrics")

	wants := []string{
		"silo_up 1\n",
		`silo_info{version="0.2.0-\"dev\""} 1`,
		"silo_hosts_total 1\n",
		`silo_host_scan_age_seconds{host="ci-1"} 300`,
		`silo_host_psi_io_full_avg10{host="ci-1"} 12.5`,
		fmt.Sprintf(`silo_host_last_apply_freed_bytes{host="ci-1"} %d`, 4<<30),
		`silo_host_last_apply_failed{host="ci-1"} 1`,
		fmt.Sprintf(`silo_disk_used_bytes{host="ci-1",mount="/"} %d`, 50<<30),
		fmt.Sprintf(`silo_disk_free_bytes{host="ci-1",mount="/"} %d`, 50<<30),
		fmt.Sprintf(`silo_owner_bytes{host="ci-1",owner="team-b"} %d`, 10<<30),
		fmt.Sprintf(`silo_owner_budget_bytes{host="ci-1",owner="team-b"} %d`, 5<<30),
		`silo_buildcache_hits_total{proto="go"} 1`,
		`silo_buildcache_puts_total{proto="go"} 1`,
		`silo_buildcache_entries{proto="go"} 1`,
		`silo_buildcache_bytes{proto="go"} 7`,
		`silo_buildcache_project_hits_total{namespace="p1",proto="go"} 1`,
		`silo_buildcache_project_misses_total{namespace="p1",proto="go"} 0`,
		`silo_buildcache_project_bytes{namespace="p1",proto="go"} 7`,
		`silo_db_templates{host="ci-1"} 1`,
		`silo_db_leases{host="ci-1"} 2`,
		`silo_db_hits_7d{host="ci-1"} 19`,
		`silo_db_builds_7d{host="ci-1"} 2`,
	}
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("/metrics missing %q\n--- body ---\n%s", w, body)
		}
	}
}

func TestConcurrentSnapshotPushesPerHostLock(t *testing.T) {
	_, ts := newServer(t)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 4; i++ {
		host := fmt.Sprintf("ci-%d", i+1)
		for j := 0; j < 4; j++ {
			wg.Add(1)
			age := time.Duration(j+1) * time.Minute
			go func(h string, a time.Duration) {
				defer wg.Done()
				resp := post(t, ts, "Bearer s3cret", snapJSON(h, a, nil))
				resp.Body.Close()
				if resp.StatusCode != http.StatusCreated {
					errs <- fmt.Errorf("%s push failed: %d", h, resp.StatusCode)
				}
			}(host, age)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	code, body := get(t, ts, "/metrics")
	if code != 200 || !strings.Contains(body, "silo_hosts_total 4\n") {
		t.Fatalf("expected 4 hosts after concurrent pushes, got %d\n%s", code, body)
	}
}
