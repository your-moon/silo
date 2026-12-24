package pool

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func snapJSON(host string, age time.Duration, mut func(*scan.Snapshot)) []byte {
	s := &scan.Snapshot{SchemaVersion: 1, Host: host, Time: now.Add(-age),
		Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 100 << 30, Used: 50 << 30, Free: 50 << 30}},
		Items: []scan.Item{{ID: "a", Name: "a", Kind: scan.KindDir, Owner: "team-b", Size: 10 << 30, Mount: "/", Path: "/a"}}}
	if mut != nil {
		mut(s)
	}
	b, _ := json.Marshal(s)
	return b
}

func newServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.Budgets = []config.Budget{{Owner: "team-b", Bytes: 5 << 30, Enforce: true}}
	s := New(t.TempDir(), "s3cret", cfg)
	s.Now = func() time.Time { return now }
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func post(t *testing.T, ts *httptest.Server, token string, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/snapshots", bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func get(t *testing.T, ts *httptest.Server, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTokenIsRequiredAndExact(t *testing.T) {
	s, ts := newServer(t)
	body := snapJSON("ci-2", time.Minute, nil)
	for name, hdr := range map[string]string{"none": "", "wrong": "Bearer s3cret2", "prefix": "Bearer s3cre", "no scheme": "s3cret", "empty bearer": "Bearer "} {
		if r := post(t, ts, hdr, body); r.StatusCode != 401 {
			t.Errorf("%s: status %d, want 401", name, r.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Data, "ci-2")); err == nil {
		t.Fatal("a refused write created data")
	}
	if r := post(t, ts, "Bearer s3cret", body); r.StatusCode != 201 {
		t.Fatalf("good token: %d", r.StatusCode)
	}
	s.Token = ""
	if r := post(t, ts, "Bearer ", body); r.StatusCode != 401 {
		t.Fatal("empty server token must refuse everything")
	}
}

func TestValidationRefusals(t *testing.T) {
	_, ts := newServer(t)
	auth := "Bearer s3cret"
	for name, body := range map[string][]byte{
		"newer schema":   snapJSON("h", time.Minute, func(s *scan.Snapshot) { s.SchemaVersion = 99 }),
		"schema 0":       snapJSON("h", time.Minute, func(s *scan.Snapshot) { s.SchemaVersion = 0 }),
		"traversal host": snapJSON("../evil", time.Minute, nil),
		"slash host":     snapJSON("a/b", time.Minute, nil),
		"empty host":     snapJSON("", time.Minute, nil),
		"future time":    snapJSON("h", -time.Hour, nil),
		"zero time":      snapJSON("h", time.Minute, func(s *scan.Snapshot) { s.Time = time.Time{} }),
	} {
		if r := post(t, ts, auth, body); r.StatusCode != 422 {
			t.Errorf("%s: status %d, want 422", name, r.StatusCode)
		}
	}
	if r := post(t, ts, auth, []byte("{torn")); r.StatusCode != 400 {
		t.Errorf("torn json: %d", r.StatusCode)
	}
}

func TestBodyLimit(t *testing.T) {
	_, ts := newServer(t)
	big := snapJSON("h", time.Minute, func(s *scan.Snapshot) { s.Warns = []string{strings.Repeat("x", MaxBody+10)} })
	if r := post(t, ts, "Bearer s3cret", big); r.StatusCode != 413 {
		t.Fatalf("status %d, want 413", r.StatusCode)
	}
}

func TestRetentionKeepsNewestPerHost(t *testing.T) {
	s, ts := newServer(t)
	s.Keep = 24 * time.Hour
	for _, age := range []time.Duration{10 * 24 * time.Hour, 5 * 24 * time.Hour, time.Hour} {
		post(t, ts, "Bearer s3cret", snapJSON("old-host", age, nil))
	}
	post(t, ts, "Bearer s3cret", snapJSON("dead-host", 40*24*time.Hour, nil))
	if n, _ := os.ReadDir(filepath.Join(s.Data, "old-host")); len(n) != 1 {
		t.Fatalf("old-host files %d, want 1", len(n))
	}
	if n, _ := os.ReadDir(filepath.Join(s.Data, "dead-host")); len(n) != 1 {
		t.Fatalf("a host's only snapshot must stay: %d", len(n))
	}
}

func TestReadsAreOpenAndRender(t *testing.T) {
	s, ts := newServer(t)
	s.Now = func() time.Time { return now.Add(-5 * time.Minute) } // the server's clock decides how long ago each arrived
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", 0, func(sn *scan.Snapshot) { sn.Time = s.Now() }))
	s.Now = func() time.Time { return now.Add(-50 * time.Minute) } // stale: > 3 x 15 min
	post(t, ts, "Bearer s3cret", snapJSON("ci-2", 0, func(sn *scan.Snapshot) { sn.Time = s.Now() }))
	s.Now = func() time.Time { return now }
	code, body := get(t, ts, "/api/v1/ui/hosts")
	if code != 200 || !strings.Contains(body, "ci-1") || !strings.Contains(body, "ci-2") || !strings.Contains(body, `"Warn":1`) {
		t.Fatalf("hosts %d\n%.600s", code, body)
	}
	code, body = get(t, ts, "/api/v1/ui/hosts/ci-1")
	if code != 200 || !strings.Contains(body, `"Host":"ci-1"`) || !strings.Contains(body, "over by") {
		t.Fatalf("host page %d", code)
	}
	if _, body = get(t, ts, "/api/v1/ui/hosts/ci-2"); !strings.Contains(body, "last scan reached the server") {
		t.Error("stale alert missing for ci-2")
	}
	if code, _ = get(t, ts, "/hosts/nope"); code != 404 {
		t.Fatalf("unknown host %d", code)
	}
	if code, _ = get(t, ts, "/hosts/..%2Fetc"); code != 404 {
		t.Fatalf("traversal host %d", code)
	}
	code, body = get(t, ts, "/healthz")
	var hz struct {
		OK   bool             `json:"ok"`
		Ages map[string]int64 `json:"last_scan_age_seconds"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &hz) != nil || !hz.OK || hz.Ages["ci-1"] != 300 || hz.Ages["ci-2"] != 3000 {
		t.Fatalf("healthz %d %s", code, body)
	}
	code, body = get(t, ts, "/api/v1/hosts")
	var hs []HostSummary
	if code != 200 || json.Unmarshal([]byte(body), &hs) != nil || len(hs) != 2 || hs[0].Owners[0].Over != 5<<30 {
		t.Fatalf("api hosts %d %s", code, body)
	}
}

func TestWritesOnlyViaPost(t *testing.T) {
	_, ts := newServer(t)
	req, _ := http.NewRequest("PUT", ts.URL+"/api/v1/snapshots", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 405 {
		t.Fatalf("PUT %d", resp.StatusCode)
	}
}

func TestCacheRefreshesOnNewSnapshot(t *testing.T) {
	_, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("h", 10*time.Minute, nil))
	_, a := get(t, ts, "/api/v1/hosts")
	post(t, ts, "Bearer s3cret", snapJSON("h", time.Minute, func(s *scan.Snapshot) { s.Disks[0].Used, s.Disks[0].Free = 90<<30, 10<<30 }))
	_, b := get(t, ts, "/api/v1/hosts")
	if a == b || !strings.Contains(b, `"used_pct":90`) {
		t.Fatalf("stale cache:\n%s", b)
	}
}

func TestTokenOKTable(t *testing.T) {
	for _, c := range []struct {
		want, hdr string
		ok        bool
	}{
		{"abc", "Bearer abc", true},
		{"abc", "Bearer abd", false},
		{"abc", "Bearer abcd", false},
		{"abc", "bearer abc", false},
		{"abc", "abc", false},
		{"", "Bearer ", false},
		{"", "", false},
	} {
		if got := tokenOK(c.want, c.hdr); got != c.ok {
			t.Errorf("tokenOK(%q,%q) = %v", c.want, c.hdr, got)
		}
	}
}

func TestMemoDirIsNotListedAsHost(t *testing.T) {
	srv, ts := newServer(t)
	if err := os.MkdirAll(filepath.Join(srv.Data, "memo", "p1"), 0o755); err != nil {
		t.Fatal(err)
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", 5*time.Minute, nil))
	code, body := get(t, ts, "/api/v1/ui/hosts")
	if code != 200 {
		t.Fatalf("dashboard %d", code)
	}
	if !strings.Contains(body, `"Missing":null`) || strings.Contains(body, `"Host":"memo"`) {
		t.Fatalf("internal memo directory was listed as a host:\n%s", body)
	}
	resp := post(t, ts, "Bearer s3cret", snapJSON("memo", time.Minute, nil))
	resp.Body.Close()
	if resp.StatusCode != 422 {
		t.Fatalf("reserved host name 'memo' accepted: %d", resp.StatusCode)
	}
}
