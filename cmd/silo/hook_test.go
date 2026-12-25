package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const hookToken = "glcbt-very-secret"

// hookJob is a clean job environment: a work tree with the given files, and nothing of the machine's own tools.
func hookJob(t *testing.T, files ...string) string {
	t.Helper()
	for _, n := range []string{"SILO_URL", "GOCACHEPROG", "GRADLE_USER_HOME", "GRADLE_RO_DEP_CACHE", "RUSTC_WRAPPER", "SCCACHE_WEBDAV_ENDPOINT",
		"TURBO_API", "TURBO_TOKEN", "TURBO_TEAM", "TURBO_TEAMID", "SILO_DB_SOCKET", "SILO_DB_LEASE", "SILO_ENV"} {
		t.Setenv(n, "")
	}
	dir := t.TempDir()
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CI_PROJECT_DIR", dir)
	t.Setenv("CI_JOB_TOKEN", hookToken)
	t.Setenv("CI_JOB_ID", "77")
	oldRO, oldSock := hookGradleRO, hookDBSocket
	hookGradleRO, hookDBSocket = filepath.Join(dir, "no-ro"), filepath.Join(dir, "no.sock")
	t.Cleanup(func() { hookGradleRO, hookDBSocket = oldRO, oldSock })
	return dir
}

// evalHook runs `silo hook`, evals what it prints in sh -eu as a job does and returns the variables asked for.
func evalHook(t *testing.T, args []string, vars ...string) (map[string]string, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	cmdHook(args, &out, &errb)
	script := "set -eu\neval \"$HOOK_OUT\"\n"
	for _, v := range vars {
		script += `printf '%s\0' "${` + v + `-<unset>}"` + "\n"
	}
	c := exec.Command("sh", "-c", script)
	c.Env = append(os.Environ(), "HOOK_OUT="+out.String())
	b, err := c.Output()
	if err != nil {
		t.Fatalf("eval: %v\n%s", err, out.String())
	}
	got := map[string]string{}
	for i, v := range strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00") {
		if i < len(vars) {
			got[vars[i]] = v
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l != "" && !strings.HasPrefix(l, "export ") {
			t.Errorf("stdout has a line that is no export: %q", l)
		}
	}
	return got, out.String(), errb.String()
}

func fakeExe(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func cacheServer(t *testing.T) string {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v8/artifacts/status", func(http.ResponseWriter, *http.Request) {})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestHookEnvPrintsNothingWithoutServerTokenOrMarkers(t *testing.T) {
	for name, tc := range map[string]struct {
		files []string
		token string
		args  []string
	}{
		"no server":     {[]string{"go.mod"}, hookToken, nil},
		"no token":      {[]string{"go.mod"}, "", []string{"--server", "http://silo:1"}},
		"empty --token": {[]string{"go.mod"}, hookToken, []string{"--server", "http://silo:1", "--token", ""}},
		"no markers":    {[]string{"README.md"}, hookToken, []string{"--server", "http://silo:1"}},
		"bad flag":      {[]string{"go.mod"}, hookToken, []string{"--server", "http://silo:1", "--nope"}},
		"help":          {[]string{"go.mod"}, hookToken, []string{"--help"}},
		"not a URL":     {[]string{"go.mod"}, hookToken, []string{"--server", "silo; rm -rf /"}},
		"missing --dir": {nil, hookToken, []string{"--server", "http://silo:1", "--dir", "/does/not/exist"}},
	} {
		t.Run(name, func(t *testing.T) {
			hookJob(t, tc.files...)
			t.Setenv("CI_JOB_TOKEN", tc.token)
			_, out, errs := evalHook(t, append([]string{"env"}, tc.args...))
			if out != "" {
				t.Errorf("stdout %q, want nothing", out)
			}
			if strings.Contains(errs, hookToken) {
				t.Errorf("stderr shows the token: %s", errs)
			}
		})
	}
}

func TestHookEnvGo(t *testing.T) {
	hookJob(t, "go.mod")
	bin := fakeExe(t, filepath.Join(t.TempDir(), "silo"))
	args := []string{"env", "--server", "http://silo.example.com:4180/", "--silo-bin", bin}
	got, out, _ := evalHook(t, args, "GOCACHEPROG", "SILO_URL", "SILO_GO_CACHE_READONLY", "SILO_GO_CACHE_DIR", "TURBO_API")
	if got["GOCACHEPROG"] != bin+" gocacheprog" || got["SILO_URL"] != "http://silo.example.com:4180" {
		t.Errorf("%v", got)
	}
	if strings.Contains(out, "READONLY") || strings.Contains(out, "SILO_GO_CACHE_DIR") || strings.Contains(out, "TURBO") {
		t.Errorf("exports nobody asked for:\n%s", out)
	}
	cache := filepath.Join(t.TempDir(), "it's a $HOME `dir`")
	got, _, _ = evalHook(t, append(args, "--read-only", "--go-cache-dir", cache), "SILO_GO_CACHE_READONLY", "SILO_GO_CACHE_DIR")
	if got["SILO_GO_CACHE_READONLY"] != "1" || got["SILO_GO_CACHE_DIR"] != cache {
		t.Errorf("%v", got)
	}
	t.Setenv("GOCACHEPROG", "mine")
	if _, out, _ := evalHook(t, args); strings.Contains(out, "GOCACHEPROG") {
		t.Errorf("replaced the job's own GOCACHEPROG:\n%s", out)
	}
}

func TestHookEnvGoBinary(t *testing.T) {
	hookJob(t, "go.mod")
	t.Setenv("SILO_URL", "http://silo:1")
	self, _ := os.Executable()
	if got, _, _ := evalHook(t, []string{"env"}, "GOCACHEPROG"); got["GOCACHEPROG"] != self+" gocacheprog" {
		t.Errorf("default binary: %v", got)
	}
	// Go fails the build when its GOCACHEPROG does not start
	if _, out, errs := evalHook(t, []string{"env", "--silo-bin", "/no/such/silo"}); out != "" || !strings.Contains(errs, "hook_silo_binary_unusable") {
		t.Errorf("a missing binary was exported: %q %s", out, errs)
	}
	spaced := fakeExe(t, filepath.Join(t.TempDir(), "my tools", "silo"))
	if got, _, _ := evalHook(t, []string{"env", "--silo-bin", spaced}, "GOCACHEPROG"); got["GOCACHEPROG"] != "'"+spaced+"' gocacheprog" {
		t.Errorf("a path with a space must be quoted for go: %v", got)
	}
}

func TestHookEnvGradle(t *testing.T) {
	for _, marker := range []string{"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"} {
		t.Run(marker, func(t *testing.T) {
			hookJob(t, marker)
			t.Setenv("SILO_URL", "http://silo:1")
			home, ro := t.TempDir(), t.TempDir()
			t.Setenv("GRADLE_USER_HOME", home)
			got, _, _ := evalHook(t, []string{"env", "--gradle-ro-cache", ro}, "GRADLE_RO_DEP_CACHE", "GOCACHEPROG")
			if got["GRADLE_RO_DEP_CACHE"] != ro || got["GOCACHEPROG"] != "" {
				t.Errorf("%v", got)
			}
			if _, err := os.Stat(filepath.Join(home, "init.d", "silo.gradle.kts")); err != nil {
				t.Error(err)
			}
		})
	}
	hookJob(t, "build.gradle")
	t.Setenv("SILO_URL", "http://silo:1")
	if _, out, _ := evalHook(t, []string{"env", "--gradle-ro-cache", "/no/such/dir"}); out != "" {
		t.Errorf("a missing cache was exported: %s", out)
	}
	hookGradleRO = t.TempDir()
	if got, _, _ := evalHook(t, []string{"env"}, "GRADLE_RO_DEP_CACHE"); got["GRADLE_RO_DEP_CACHE"] != hookGradleRO {
		t.Errorf("the host's default cache: %v", got)
	}
	// a home that can not be written is said and changes nothing else
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o644)
	t.Setenv("GRADLE_USER_HOME", file)
	got, _, errs := evalHook(t, []string{"env"}, "GRADLE_RO_DEP_CACHE")
	if got["GRADLE_RO_DEP_CACHE"] != hookGradleRO || !strings.Contains(errs, "hook_gradle_init_failed") {
		t.Errorf("%v %s", got, errs)
	}
	t.Setenv("GRADLE_RO_DEP_CACHE", "/mine")
	if _, out, _ := evalHook(t, []string{"env"}); strings.Contains(out, "GRADLE_RO") {
		t.Errorf("replaced the job's own cache: %s", out)
	}
}

func TestHookEnvCargoAndTurboNeverPrintTheJobToken(t *testing.T) {
	hookJob(t, "Cargo.toml", "turbo.json")
	url := cacheServer(t)
	path := t.TempDir()
	fakeExe(t, filepath.Join(path, "sccache"))
	t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))
	// also when the runner's config passes the same token by flag
	for _, args := range [][]string{{"env", "--server", url}, {"env", "--server", url, "--token", hookToken}} {
		got, out, errs := evalHook(t, args, "SCCACHE_WEBDAV_ENDPOINT", "SCCACHE_WEBDAV_USERNAME", "SCCACHE_WEBDAV_PASSWORD", "RUSTC_WRAPPER", "TURBO_API", "TURBO_TEAM", "TURBO_TOKEN")
		if strings.Contains(out+errs, hookToken) {
			t.Fatalf("the token is printed:\n%s%s", out, errs)
		}
		for k, want := range map[string]string{"SCCACHE_WEBDAV_ENDPOINT": url + "/sccache", "SCCACHE_WEBDAV_USERNAME": "silo", "SCCACHE_WEBDAV_PASSWORD": hookToken,
			"RUSTC_WRAPPER": "sccache", "TURBO_API": url, "TURBO_TEAM": "silo", "TURBO_TOKEN": hookToken} {
			if got[k] != want {
				t.Errorf("%s = %q, want %q", k, got[k], want)
			}
		}
	}
	got, _, _ := evalHook(t, []string{"env", "--server", url, "--token", "it's another"}, "TURBO_TOKEN", "SCCACHE_WEBDAV_PASSWORD")
	if got["TURBO_TOKEN"] != "it's another" || got["SCCACHE_WEBDAV_PASSWORD"] != "it's another" {
		t.Errorf("--token: %v", got)
	}
}

func TestHookEnvLeavesTheJobsOwnCachesAlone(t *testing.T) {
	hookJob(t, "Cargo.toml", "turbo.json")
	url := cacheServer(t)
	t.Setenv("SCCACHE_WEBDAV_ENDPOINT", "http://own")
	t.Setenv("TURBO_TOKEN", "own")
	if _, out, _ := evalHook(t, []string{"env", "--server", url}); out != "" {
		t.Errorf("%s", out)
	}
	t.Setenv("SCCACHE_WEBDAV_ENDPOINT", "")
	t.Setenv("RUSTC_WRAPPER", "mine")
	if _, out, _ := evalHook(t, []string{"env", "--server", url}); strings.Contains(out, "RUSTC_WRAPPER") || !strings.Contains(out, "SCCACHE_WEBDAV_ENDPOINT") {
		t.Errorf("%s", out)
	}
}

// sccache refuses to start without its storage, which would fail every cargo build while the server is down.
func TestHookEnvSkipsSccacheWhenTheServerCanNotServeIt(t *testing.T) {
	hookJob(t, "Cargo.toml")
	dead := httptest.NewServer(http.NotFoundHandler())
	for _, state := range []string{"no build cache", "down"} {
		if _, out, errs := evalHook(t, []string{"env", "--server", dead.URL}); out != "" || !strings.Contains(errs, "hook_sccache_skipped") {
			t.Errorf("%s: %q %s", state, out, errs)
		}
		dead.Close()
	}
}

func TestHookPostBuildReleasesTheJobsLeases(t *testing.T) {
	hookJob(t)
	t.Setenv("SILO_DB_LEASE", "somebody_elses")
	dir, err := os.MkdirTemp("", "hook") // t.TempDir is too long for a unix socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "db.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	status := 200
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		in["path"] = r.URL.Path
		got = append(got, in)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"released":2}`))
	})}
	go srv.Serve(l)
	defer srv.Shutdown(context.Background())

	run := func(args ...string) (string, string) {
		var out, errb bytes.Buffer
		cmdHook(append([]string{"post-build"}, args...), &out, &errb)
		return out.String(), errb.String()
	}
	if out, errs := run("--socket", sock); out != "" || !strings.Contains(errs, `"leases":2`) {
		t.Errorf("%q %q", out, errs)
	}
	hookDBSocket = sock
	run()
	if len(got) != 2 {
		t.Fatalf("requests: %v", got)
	}
	for _, r := range got {
		if r["path"] != "/v1/release" || r["holder"] != "77" || r["names"] != nil {
			t.Errorf("release of anything but this job's leases: %v", r)
		}
	}
	status = 500
	if out, errs := run(); out != "" || !strings.Contains(errs, "hook_db_release_failed") {
		t.Errorf("a failing daemon: %q %q", out, errs)
	}
	t.Setenv("CI_JOB_ID", "")
	run() // no job: nothing to release
	hookDBSocket = "/no/such.sock"
	t.Setenv("CI_JOB_ID", "77")
	if out, errs := run(); out+errs != "" {
		t.Errorf("a host without the engine: %q %q", out, errs)
	}
	if len(got) != 3 {
		t.Errorf("requests: %v", got)
	}
}

// The log goes to a job's log and to the collectors, one JSON object per line with the standard fields.
func TestHookLogFieldsAndUnknownCommand(t *testing.T) {
	hookJob(t)
	for _, args := range [][]string{nil, {"nope"}} {
		var out, errb bytes.Buffer
		cmdHook(args, &out, &errb)
		var line map[string]any
		if err := json.Unmarshal(errb.Bytes(), &line); err != nil || out.Len() != 0 {
			t.Fatalf("%v: %q %q", err, out.String(), errb.String())
		}
		for _, k := range []string{"@timestamp", "level", "message", "service", "env", "request_id", "logger"} {
			if line[k] == nil {
				t.Errorf("no %s in %v", k, line)
			}
		}
		if line["request_id"] != "77" {
			t.Errorf("%v", line)
		}
	}
}
