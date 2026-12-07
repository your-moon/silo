package agentcfg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/topo"
)

const goodCfg = "mode: auto\nscan_interval: 10m\n"
const localCfg = "scan_interval: 20m\n"

type fixture struct {
	dir, token, local string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	d := t.TempDir()
	f := fixture{dir: filepath.Join(d, "state"), token: filepath.Join(d, "token"), local: filepath.Join(d, "silo.yaml")}
	os.WriteFile(f.token, []byte("host-token\n"), 0o600)
	os.WriteFile(f.local, []byte(localCfg), 0o644)
	return f
}

func (f fixture) opts(url string) Options {
	return Options{Server: url, TokenFile: f.token, Host: "ci-2", LocalPath: f.local, StateDir: f.dir, Persist: true, Timeout: 500 * time.Millisecond}
}

// serve answers GET /api/v1/config/ci-2 with body and its real sha, unless sha is set.
func serve(t *testing.T, status int, body, sha string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer host-token" || r.URL.Path != "/api/v1/config/ci-2" {
			http.Error(w, "no", 401)
			return
		}
		s := sha
		if s == "" {
			s = sha256hex([]byte(body))
		}
		w.Header().Set(ShaHeader, s)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestServerConfigIsUsedAndKept(t *testing.T) {
	f := newFixture(t)
	ts := serve(t, 200, goodCfg, "")
	r, err := Resolve(context.Background(), f.opts(ts.URL))
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != SourceServer || r.Cfg.ScanInterval != "10m" || r.Cfg.Mode != "auto" || r.Note != "" || r.Err != "" {
		t.Fatalf("%+v", r)
	}
	if r.SHA != sha256hex([]byte(goodCfg)) {
		t.Errorf("sha %s", r.SHA)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, LastGoodFile)); string(b) != goodCfg {
		t.Errorf("last good copy %q", b)
	}
}

func TestPersistOffLeavesNoCopy(t *testing.T) {
	f := newFixture(t)
	ts := serve(t, 200, goodCfg, "")
	o := f.opts(ts.URL)
	o.Persist = false
	if r, err := Resolve(context.Background(), o); err != nil || r.Source != SourceServer {
		t.Fatal(r, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, LastGoodFile)); err == nil {
		t.Fatal("print-roots (root) must not leave a last-good file")
	}
}

func TestServerDownFallsBackToLastGoodThenLocal(t *testing.T) {
	f := newFixture(t)
	ts := serve(t, 200, goodCfg, "")
	if _, err := Resolve(context.Background(), f.opts(ts.URL)); err != nil {
		t.Fatal(err)
	}
	ts.Close()
	r, err := Resolve(context.Background(), f.opts(ts.URL))
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != SourceLastGood || r.Cfg.ScanInterval != "10m" || !strings.Contains(r.Note, "unreachable") || r.Err != "" {
		t.Fatalf("server down: %+v", r)
	}
	if r.SHA != sha256hex([]byte(goodCfg)) {
		t.Errorf("the last-good sha must be the sha of that copy: %s", r.SHA)
	}
	os.Remove(filepath.Join(f.dir, LastGoodFile))
	r, err = Resolve(context.Background(), f.opts(ts.URL))
	if err != nil || r.Source != SourceLocal || r.Cfg.ScanInterval != "20m" || r.Note == "" {
		t.Fatalf("no last good: %+v %v", r, err)
	}
	if r.SHA != sha256hex([]byte(localCfg)) {
		t.Errorf("local sha %s", r.SHA)
	}
}

func TestInvalidServerConfigIsRefusedAndLastGoodKept(t *testing.T) {
	for name, c := range map[string]struct{ body, sha string }{
		"bad mode":    {"mode: yolo\n", ""},
		"unknown key": {"scan_intervall: 5m\n", ""},
		"not yaml":    {"a: [", ""},
		"sha differs": {goodCfg, strings.Repeat("0", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			good := serve(t, 200, goodCfg, "")
			Resolve(context.Background(), f.opts(good.URL))
			bad := serve(t, 200, c.body, c.sha)
			r, err := Resolve(context.Background(), f.opts(bad.URL))
			if err != nil {
				t.Fatal(err)
			}
			if r.Source != SourceLastGood || r.Cfg.ScanInterval != "10m" {
				t.Fatalf("a refused config must fall back to the last good one: %+v", r)
			}
			if !strings.Contains(r.Err, "refused") {
				t.Errorf("Err %q must say the config was refused (the page raises an alert from it)", r.Err)
			}
			if b, _ := os.ReadFile(filepath.Join(f.dir, LastGoodFile)); string(b) != goodCfg {
				t.Errorf("the last good copy was replaced by a refused one: %q", b)
			}
		})
	}
}

func TestRefusedConfigWithNoLastGoodUsesLocal(t *testing.T) {
	f := newFixture(t)
	bad := serve(t, 200, "mode: yolo\n", "")
	r, err := Resolve(context.Background(), f.opts(bad.URL))
	if err != nil || r.Source != SourceLocal || r.Err == "" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestNoFleetOnServerIsNotAFailure(t *testing.T) {
	f := newFixture(t)
	ts := serve(t, 404, "no fleet.yaml", "")
	r, err := Resolve(context.Background(), f.opts(ts.URL))
	if err != nil || r.Source != SourceLocal || r.Note != "" || r.Err != "" {
		t.Fatalf("404 means central config is off: %+v %v", r, err)
	}
}

func TestServerErrorsFallBack(t *testing.T) {
	for _, status := range []int{401, 403, 500, 503} {
		f := newFixture(t)
		ts := serve(t, status, "denied", "")
		r, err := Resolve(context.Background(), f.opts(ts.URL))
		if err != nil || r.Source != SourceLocal || r.Note == "" {
			t.Errorf("status %d: %+v %v", status, r, err)
		}
	}
}

func TestSlowServerIsGivenUpOn(t *testing.T) {
	f := newFixture(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(2 * time.Second) }))
	defer slow.Close()
	o := f.opts(slow.URL)
	o.Timeout = 100 * time.Millisecond
	start := time.Now()
	r, err := Resolve(context.Background(), o)
	if err != nil || r.Source != SourceLocal {
		t.Fatalf("%+v %v", r, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a slow server held the scan for %v", d)
	}
}

func TestNoServerIsLocalOnly(t *testing.T) {
	f := newFixture(t)
	r, err := Resolve(context.Background(), Options{LocalPath: f.local, StateDir: f.dir})
	if err != nil || r.Source != SourceLocal || r.Note != "" {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = Resolve(context.Background(), Options{})
	if err != nil || r.Cfg == nil {
		t.Fatalf("no server and no local file: built-in defaults: %+v %v", r, err)
	}
	if _, err := Resolve(context.Background(), Options{LocalPath: filepath.Join(f.dir, "missing.yaml")}); err == nil {
		t.Fatal("an unreadable local config is an error")
	}
}

func TestMissingTokenFileFallsBack(t *testing.T) {
	f := newFixture(t)
	ts := serve(t, 200, goodCfg, "")
	o := f.opts(ts.URL)
	o.TokenFile = filepath.Join(f.dir, "no-token")
	r, err := Resolve(context.Background(), o)
	if err != nil || r.Source != SourceLocal || !strings.Contains(r.Note, "token") {
		t.Fatalf("%+v %v", r, err)
	}
}

func sha256hex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

const peersJSON = `{"guest_growth":{"/srv/ci/data":{"bytes":36507222016,"note":"guest ci-2 may still grow 34.0 GiB"}},"host_psi":{"host":"ci-1","full_avg10":61.5,"age_seconds":40}}`

// servePeers is serve plus the peers header, and records the pressure header the agent sent.
func servePeers(t *testing.T, peers string, gotPSI *string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotPSI = r.Header.Get(IOFullHeader)
		w.Header().Set(ShaHeader, sha256hex([]byte(goodCfg)))
		if peers != "" {
			w.Header().Set(PeersHeader, peers)
		}
		w.Write([]byte(goodCfg))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestPeersAreReadSentPSIAndGrowthSavedWithoutPSI(t *testing.T) {
	f := newFixture(t)
	var sent string
	ts := servePeers(t, peersJSON, &sent)
	o := f.opts(ts.URL)
	o.PSI = func() (float64, bool) { return 12.345, true }
	r, err := Resolve(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if sent != "12.35" {
		t.Errorf("sent pressure %q", sent)
	}
	if g := r.GuestGrowth()["/srv/ci/data"]; g.Bytes != 36507222016 || !strings.Contains(g.Note, "ci-2") {
		t.Fatalf("growth %+v", r.Peers)
	}
	if r.Peers.HostPSI == nil || r.Peers.HostPSI.Full != 61.5 || r.FetchedAt.IsZero() {
		t.Fatalf("psi %+v", r.Peers)
	}
	saved, _ := os.ReadFile(filepath.Join(f.dir, PeersFile))
	if !strings.Contains(string(saved), "guest_growth") || strings.Contains(string(saved), "host_psi") {
		t.Fatalf("saved peers %s: growth is kept, a minutes-old pressure never", saved)
	}
	// the server goes away: config and growth come from the last good copy, the pressure does not
	ts.Close()
	r2, err := Resolve(context.Background(), o)
	if err != nil || r2.Source != SourceLastGood {
		t.Fatalf("%+v %v", r2, err)
	}
	if r2.GuestGrowth()["/srv/ci/data"].Bytes != 36507222016 || r2.Peers.HostPSI != nil {
		t.Fatalf("fallback peers %+v", r2.Peers)
	}
}

func TestBrokenOrMissingPeersNeverFailTheRun(t *testing.T) {
	for _, h := range []string{"", "{not json", `{"guest_growth": 5}`} {
		f := newFixture(t)
		var sent string
		ts := servePeers(t, h, &sent)
		r, err := Resolve(context.Background(), f.opts(ts.URL))
		if err != nil || r.Source != SourceServer || len(r.GuestGrowth()) != 0 {
			t.Errorf("%q: %+v %v", h, r, err)
		}
		if sent != "" {
			t.Errorf("no pressure source configured, yet %q was sent", sent)
		}
	}
}

func TestPressureFuncTakesTheBackingHostsReadingWhileFresh(t *testing.T) {
	own := func() (float64, bool) { return 8, true }
	r := &Result{Peers: &topo.Peers{HostPSI: &topo.HostPSI{Host: "sb", Full: 60, AgeSeconds: 100}}, FetchedAt: time.Now()}
	if v, ok := r.PressureFunc(own)(); !ok || v != 60 {
		t.Fatalf("fresh host reading: %v %v, want 60", v, ok)
	}
	r.FetchedAt = time.Now().Add(-4 * time.Minute) // 100 s + 240 s = 340 s: older than 5 min by the time the scan asks
	if v, _ := r.PressureFunc(own)(); v != 8 {
		t.Fatalf("aged reading used: %v", v)
	}
	if v, _ := (&Result{}).PressureFunc(own)(); v != 8 {
		t.Fatal("no peers: own pressure")
	}
	if v, _ := (*Result)(nil).PressureFunc(own)(); v != 8 {
		t.Fatal("nil result: own pressure")
	}
	// a copy read from disk has no fetch time: its pressure is never fresh
	saved := &Result{Peers: &topo.Peers{HostPSI: &topo.HostPSI{Full: 99}}}
	if v, _ := saved.PressureFunc(own)(); v != 8 {
		t.Fatalf("saved reading used: %v", v)
	}
}
