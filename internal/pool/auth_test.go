package pool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/your-moon/silo/internal/agentcfg"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/hosts"
	"github.com/your-moon/silo/internal/scan"
)

const enroll = "enr0ll-s3cret"

type env struct {
	s     *Server
	ts    *httptest.Server
	dir   string
	fleet string
	bin   string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{dir: dir, fleet: filepath.Join(dir, "fleet.yaml"), bin: filepath.Join(dir, "silo.bin")}
	s := New(filepath.Join(dir, "data"), "s3cret", config.Default())
	s.Now = func() time.Time { return now }
	s.Version = "v-server"
	s.EnrollTokenFile = filepath.Join(dir, "enroll-token")
	s.FleetPath = e.fleet
	s.BinaryPath = e.bin
	s.Deploy = fstest.MapFS{
		"install.sh":         {Data: []byte("#!/bin/sh\nDEFAULT_SERVER=\"" + serverMarker + "\"\n")},
		"silo-scan.service":  {Data: []byte("[Unit]\n")},
		"silo-scan.timer":    {Data: []byte("[Timer]\n")},
		"secret.txt":         {Data: []byte("nope")},
		"silo-evil.service/": {Data: nil},
	}
	os.MkdirAll(s.Data, 0o755)
	os.WriteFile(s.EnrollTokenFile, []byte(enroll+"\n"), 0o640)
	os.WriteFile(e.bin, []byte("\x7fELF pretend binary"), 0o755)
	e.s = s
	e.ts = httptest.NewServer(s.Handler())
	t.Cleanup(e.ts.Close)
	return e
}

func (e *env) req(t *testing.T, method, path, auth string, body []byte) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func joinBody(host, tok string, force bool) []byte {
	b, _ := json.Marshal(map[string]any{"enroll_token": tok, "host": host, "force": force})
	return b
}

// join enrolls a host through the real endpoint and returns its token.
func (e *env) join(t *testing.T, host string) string {
	t.Helper()
	code, body, _ := e.req(t, "POST", "/api/v1/join", "", joinBody(host, enroll, false))
	if code != 201 {
		t.Fatalf("join %s: %d %s", host, code, body)
	}
	var out struct{ Token string }
	json.Unmarshal([]byte(body), &out)
	return out.Token
}

func (e *env) push(t *testing.T, tok, snapHost string) int {
	t.Helper()
	code, _, _ := e.req(t, "POST", "/api/v1/snapshots", "Bearer "+tok, snapJSON(snapHost, time.Minute, nil))
	return code
}

func TestTokenBindsToItsHost(t *testing.T) {
	e := newEnv(t)
	t1, other := e.join(t, "ci-2"), e.join(t, "ci-1")
	if c := e.push(t, t1, "ci-2"); c != 201 {
		t.Fatalf("own token: %d", c)
	}
	if c := e.push(t, t1, "ci-1"); c != 403 {
		t.Fatalf("ci-2's token pushing as ci-1: %d, want 403", c)
	}
	if c := e.push(t, other, "ci-2"); c != 403 {
		t.Fatalf("ci-1's token pushing as ci-2: %d, want 403", c)
	}
	if _, err := os.Stat(filepath.Join(e.s.Data, "ci-1")); err == nil {
		t.Fatal("a refused push created the other host's data")
	}
	if c := e.push(t, other, "ci-1"); c != 201 {
		t.Fatalf("ci-1 own token: %d", c)
	}
	if c := e.push(t, t1+"x", "ci-2"); c != 401 {
		t.Fatalf("unknown token: %d", c)
	}
}

func TestLegacyTokenOnlyForHostsThatHaveNotJoined(t *testing.T) {
	e := newEnv(t)
	e.join(t, "ci-2")
	if c := e.push(t, "s3cret", "old-host"); c != 201 {
		t.Fatalf("legacy token, host not joined: %d", c)
	}
	if c := e.push(t, "s3cret", "ci-2"); c != 403 {
		t.Fatalf("legacy token for a joined host: %d, want 403 (a joined host's name is bound to its token)", c)
	}
	e.s.NoLegacy = true
	if c := e.push(t, "s3cret", "old-host"); c != 401 {
		t.Fatalf("--no-legacy-token: %d, want 401", c)
	}
}

func TestLegacyFailsClosedWhenHostsFileIsTorn(t *testing.T) {
	e := newEnv(t)
	os.WriteFile(e.s.Hosts.Path, []byte("{torn"), 0o640)
	if c := e.push(t, "s3cret", "anyone"); c == 201 {
		t.Fatal("the shared token got through while hosts.json was unreadable")
	}
}

func TestRevokedTokenIsRefusedEverywhere(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-2")
	os.WriteFile(e.fleet, []byte("hosts: {ci-2: {mode: auto}}\n"), 0o644)
	if c := e.push(t, tok, "ci-2"); c != 201 {
		t.Fatal(c)
	}
	if code, _, _ := e.req(t, "GET", "/api/v1/config/ci-2", "Bearer "+tok, nil); code != 200 {
		t.Fatalf("config before revoke: %d", code)
	}
	// the operator revokes through the CLI's own Store instance on the same file
	if err := hosts.NewStore(e.s.Hosts.Path).Revoke("ci-2"); err != nil {
		t.Fatal(err)
	}
	if c := e.push(t, tok, "ci-2"); c != 403 {
		t.Fatalf("push after revoke: %d, want 403", c)
	}
	if code, _, _ := e.req(t, "GET", "/api/v1/config/ci-2", "Bearer "+tok, nil); code != 403 {
		t.Fatalf("config after revoke: %d, want 403", code)
	}
	// the legacy token must not become a way back in for a revoked host's name
	if c := e.push(t, "s3cret", "ci-2"); c != 403 {
		t.Fatalf("legacy token for a revoked host: %d", c)
	}
}

func TestJoinRefusals(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		body []byte
		want int
	}{
		"bad enroll token": {joinBody("h", "wrong", false), 401},
		"empty enroll":     {joinBody("h", "", false), 401},
		"bad host name":    {joinBody("../evil", enroll, false), 422},
		"empty host":       {joinBody("", enroll, false), 422},
		"torn body":        {[]byte("{x"), 400},
	} {
		if code, _, _ := e.req(t, "POST", "/api/v1/join", "", c.body); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	if hs, _ := e.s.Hosts.List(); len(hs) != 0 {
		t.Fatalf("a refused join enrolled %v", hs)
	}
	// the legacy push token is not an enroll token
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("h", "s3cret", false)); code != 401 {
		t.Fatalf("legacy token as enroll token: %d", code)
	}
}

func TestJoinDisabledWithoutEnrollToken(t *testing.T) {
	e := newEnv(t)
	os.Remove(e.s.EnrollTokenFile)
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("h", "", false)); code != 404 {
		t.Fatalf("no enroll token file: %d, want 404", code)
	}
	os.WriteFile(e.s.EnrollTokenFile, []byte("\n"), 0o640)
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("h", "", false)); code != 404 {
		t.Fatalf("empty enroll token file: %d, an empty token must never match an empty guess", code)
	}
}

func TestRejoinNeedsForceAndRotatesToken(t *testing.T) {
	e := newEnv(t)
	old := e.join(t, "ci-2")
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("ci-2", enroll, false)); code != 409 {
		t.Fatalf("re-join without force: %d, want 409", code)
	}
	if c := e.push(t, old, "ci-2"); c != 201 {
		t.Fatalf("a refused re-join must leave the old token working: %d", c)
	}
	code, body, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("ci-2", enroll, true))
	if code != 201 {
		t.Fatalf("forced re-join: %d", code)
	}
	var out struct{ Token string }
	json.Unmarshal([]byte(body), &out)
	if out.Token == "" || out.Token == old {
		t.Fatal("no new token")
	}
	if c := e.push(t, old, "ci-2"); c != 401 {
		t.Fatalf("the old token after rotation: %d, want 401", c)
	}
	if c := e.push(t, out.Token, "ci-2"); c != 201 {
		t.Fatalf("the new token: %d", c)
	}
	raw, _ := os.ReadFile(e.s.Hosts.Path)
	if strings.Contains(string(raw), out.Token) || strings.Contains(string(raw), old) {
		t.Fatal("hosts.json holds a token")
	}
}

func TestJoinIsRateLimited(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < JoinPerMinute; i++ {
		if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("h", "wrong", false)); code != 401 {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	// the limit counts the failed attempts of one address, so a guessing run is cut off; that address waits too
	if code, _, h := e.req(t, "POST", "/api/v1/join", "", joinBody("h", enroll, false)); code != 429 || h.Get("Retry-After") == "" {
		t.Fatalf("attempt %d: %d, want 429", JoinPerMinute+1, code)
	}
	later := now.Add(61 * time.Second)
	e.s.Now = func() time.Time { return later }
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("h", enroll, false)); code != 201 {
		t.Fatalf("after the window: %d", code)
	}
}

const fleetYAML = `
defaults:
  scan_interval: 15m
groups:
  runners:
    hosts: [ci-2]
    walk_workers: 3
hosts:
  ci-2:
    mode: auto
`

func TestConfigEndpoint(t *testing.T) {
	e := newEnv(t)
	tok, other := e.join(t, "ci-2"), e.join(t, "other")
	path := "/api/v1/config/ci-2"
	if code, _, _ := e.req(t, "GET", path, "Bearer "+tok, nil); code != 404 {
		t.Fatalf("no fleet.yaml: %d, want 404", code)
	}
	os.WriteFile(e.fleet, []byte(fleetYAML), 0o644)
	code, body, h := e.req(t, "GET", path, "Bearer "+tok, nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	sum := sha256.Sum256([]byte(body))
	if h.Get(agentcfg.ShaHeader) != hex.EncodeToString(sum[:]) {
		t.Error("the sha256 header is not the sha256 of the body")
	}
	cfg, err := config.Parse([]byte(body), true)
	if err != nil || cfg.Mode != "auto" || cfg.WalkWorkers != 3 || cfg.ScanInterval != "15m" {
		t.Fatalf("merged config: %+v %v\n%s", cfg, err, body)
	}
	for name, auth := range map[string]string{"none": "", "another host's token": "Bearer " + other, "legacy token": "Bearer s3cret", "garbage": "Bearer nope"} {
		if code, _, _ := e.req(t, "GET", path, auth, nil); code != 401 && code != 403 {
			t.Errorf("%s: %d, want 401/403", name, code)
		}
	}
	// a joined host the file does not list: defaults, forced to observe
	code, body, _ = e.req(t, "GET", "/api/v1/config/other", "Bearer "+other, nil)
	cfg, err = config.Parse([]byte(body), true)
	if code != 200 || err != nil || cfg.Mode != "observe" {
		t.Fatalf("unlisted host: %d %v mode %q", code, err, cfg.Mode)
	}
}

func TestBadFleetEditKeepsLastGoodAndShowsOnPage(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-2")
	os.WriteFile(e.fleet, []byte(fleetYAML), 0o644)
	_, good, _ := e.req(t, "GET", "/api/v1/config/ci-2", "Bearer "+tok, nil)
	os.WriteFile(e.fleet, []byte("hosts: {ci-2: {mode: yolo}}\n"), 0o644)
	code, body, _ := e.req(t, "GET", "/api/v1/config/ci-2", "Bearer "+tok, nil)
	if code != 200 || body != good {
		t.Fatalf("a bad fleet.yaml must leave the last good config served: %d\n%s", code, body)
	}
	e.push(t, tok, "ci-2")
	_, page, _ := e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	if !strings.Contains(page, "fleet.yaml refused") {
		t.Errorf("the page does not say fleet.yaml was refused:\n%.400s", page)
	}
	os.WriteFile(e.fleet, []byte(fleetYAML+"\n# fixed\n"), 0o644)
	_, page, _ = e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	if strings.Contains(page, "fleet.yaml refused") {
		t.Error("the notice stays after the file is fixed")
	}
}

func TestPageMarksLegacyAndNewHosts(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-2")
	os.WriteFile(e.fleet, []byte(fleetYAML), 0o644)
	e.push(t, tok, "ci-2")
	e.push(t, "s3cret", "old-host")
	code, page, _ := e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	if code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{"legacy token", "new host"} {
		if !strings.Contains(page, want) {
			t.Errorf("fleet page lacks %q", want)
		}
	}
	_, hp, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-2", "", nil)
	_, old, _ := e.req(t, "GET", "/api/v1/ui/hosts/old-host", "", nil)
	if !strings.Contains(hp, "host token") || !strings.Contains(old, "new host: observe mode until listed in fleet.yaml") || !strings.Contains(old, "legacy token") {
		t.Errorf("host pages lack their token and new-host notes:\n%.300s\n%.300s", hp, old)
	}
	_, js, _ := e.req(t, "GET", "/api/v1/hosts", "", nil)
	var hs []HostSummary
	json.Unmarshal([]byte(js), &hs)
	auth := map[string]string{}
	for _, h := range hs {
		auth[h.Host] = h.Auth
	}
	if auth["ci-2"] != "host-token" || auth["old-host"] != "legacy-token" {
		t.Errorf("api auth %v", auth)
	}
}

func TestPageShowsDriftPerHost(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-2")
	body := snapJSON("ci-2", time.Minute, func(s *scan.Snapshot) {
		s.Agent = &scan.Agent{Version: "v-old", ConfigSHA: "abcdef0123456789abcdef", ConfigSource: "last-good", Mode: "observe",
			ConfigNote: "server unreachable", SandboxProblems: []string{"clean root /var/lib/x not in the sandbox: re-run install.sh"}}
	})
	if code, _, _ := e.req(t, "POST", "/api/v1/snapshots", "Bearer "+tok, body); code != 201 {
		t.Fatal(code)
	}
	_, page, _ := e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	for _, want := range []string{"v-old", `"Drift":true`, "config from last-good", "mode observe"} {
		if !strings.Contains(page, want) {
			t.Errorf("fleet page lacks %q", want)
		}
	}
	_, page, _ = e.req(t, "GET", "/api/v1/ui/hosts/ci-2", "", nil)
	for _, want := range []string{"v-old", "abcdef012345", "last-good", "observe", "differs from the server's v-server", "not in the sandbox: re-run install.sh", "server unreachable"} {
		if !strings.Contains(page, want) {
			t.Errorf("host page lacks %q", want)
		}
	}
	// same version as the server: no flag
	body = snapJSON("ci-2", 30*time.Second, func(s *scan.Snapshot) {
		s.Agent = &scan.Agent{Version: "v-server", ConfigSource: "server", Mode: "auto"}
	})
	e.req(t, "POST", "/api/v1/snapshots", "Bearer "+tok, body)
	_, page, _ = e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	_, hp, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-2", "", nil)
	if strings.Contains(hp, "differs from the server") || strings.Contains(page, `"Drift":true`) {
		t.Error("a host on the server's version is flagged")
	}
}

func TestInstallScriptCarriesServerAddress(t *testing.T) {
	e := newEnv(t)
	code, body, _ := e.req(t, "GET", "/install.sh", "", nil)
	host := strings.TrimPrefix(e.ts.URL, "http://")
	if code != 200 || !strings.Contains(body, `DEFAULT_SERVER="http://`+host+`"`) {
		t.Fatalf("%d\n%s", code, body)
	}
	// the Host header lands in a shell script: anything but host:port is refused
	for _, bad := range []string{"x\"; rm -rf /; \"", "a b", "evil.com/path", "$(id)", "a:1;b"} {
		req, _ := http.NewRequest("GET", e.ts.URL+"/install.sh", nil)
		req.Host = bad
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue // the client itself refuses some
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 200 && strings.Contains(string(b), bad) {
			t.Errorf("Host %q reached the script", bad)
		}
	}
}

func TestDeployFilesAllowlist(t *testing.T) {
	e := newEnv(t)
	if code, _, _ := e.req(t, "GET", "/deploy/silo-scan.service", "", nil); code != 200 {
		t.Errorf("unit: %d", code)
	}
	for _, p := range []string{"/deploy/secret.txt", "/deploy/install.sh", "/deploy/..%2Fdata", "/deploy/silo-evil.service", "/deploy/silo-scan.service.bak"} {
		if code, _, _ := e.req(t, "GET", p, "", nil); code == 200 {
			t.Errorf("%s served", p)
		}
	}
}

func TestDownloadServesBinaryWithItsSha256(t *testing.T) {
	e := newEnv(t)
	code, body, h := e.req(t, "GET", "/download/silo", "", nil)
	sum := sha256.Sum256([]byte(body))
	if code != 200 || h.Get(ShaHeader) != hex.EncodeToString(sum[:]) || h.Get(VersionHeader) != "v-server" {
		t.Fatalf("%d sha %q version %q", code, h.Get(ShaHeader), h.Get(VersionHeader))
	}
	if body != "\x7fELF pretend binary" {
		t.Fatalf("body %q", body)
	}
	// a replaced binary is re-hashed
	os.WriteFile(e.bin, []byte("new build"), 0o755)
	later := time.Now().Add(time.Minute)
	os.Chtimes(e.bin, later, later)
	_, body2, h2 := e.req(t, "GET", "/download/silo", "", nil)
	sum2 := sha256.Sum256([]byte(body2))
	if body2 != "new build" || h2.Get(ShaHeader) != hex.EncodeToString(sum2[:]) {
		t.Fatalf("stale hash after the binary changed: %q %s", body2, h2.Get(ShaHeader))
	}
}

func TestDownloadRefusedOnNonLinuxServerWithoutBinary(t *testing.T) {
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		t.Skip("this server is linux/amd64")
	}
	e := newEnv(t)
	e.s.BinaryPath = ""
	if code, _, _ := e.req(t, "GET", "/download/silo", "", nil); code != 501 {
		t.Fatalf("%d, want 501", code)
	}
}

// join --force with only the enroll token must not undo a revoke.
func TestJoinForceDoesNotUnrevoke(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-2")
	if err := hosts.NewStore(e.s.Hosts.Path).Revoke("ci-2"); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("ci-2", enroll, force)); code != 403 {
			t.Fatalf("join of a revoked host (force=%v): %d, want 403", force, code)
		}
	}
	if c := e.push(t, tok, "ci-2"); c != 403 {
		t.Fatalf("the revoked token works again: %d", c)
	}
	if err := hosts.NewStore(e.s.Hosts.Path).Delete("ci-2"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.req(t, "POST", "/api/v1/join", "", joinBody("ci-2", enroll, false)); code != 201 {
		t.Fatalf("join after the operator deleted the host: %d", code)
	}
}

// joinFrom calls the join handler as a client at addr.
func (e *env) joinFrom(t *testing.T, addr, host, tok string) int {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/join", bytes.NewReader(joinBody(host, tok, false)))
	req.RemoteAddr = addr
	rec := httptest.NewRecorder()
	e.s.join(rec, req)
	return rec.Code
}

// A noisy address must not lock out the others, and a correct token is never counted as a failure.
func TestJoinRateLimitIsPerAddressAndCountsFailuresOnly(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < JoinPerMinute; i++ {
		if c := e.joinFrom(t, "203.0.113.9:5555", "h", "wrong"); c != 401 {
			t.Fatalf("attempt %d: %d", i, c)
		}
	}
	if c := e.joinFrom(t, "203.0.113.9:6666", "h", "wrong"); c != 429 {
		t.Fatalf("the noisy address (another port) is not cut off: %d", c)
	}
	if c := e.joinFrom(t, "198.51.100.7:1", "good-1", enroll); c != 201 {
		t.Fatalf("a good join from another address was blocked by the noisy one: %d", c)
	}
	// good joins from one address never count: more than the limit in a row all succeed
	for i := 0; i < JoinPerMinute+3; i++ {
		if c := e.joinFrom(t, "198.51.100.8:1", fmt.Sprintf("ok-%d", i), enroll); c != 201 {
			t.Fatalf("good join %d: %d", i, c)
		}
	}
}
