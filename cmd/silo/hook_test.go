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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
)

const hookToken = "glcbt-very-secret"

// hookJob is a clean job environment: a work tree with the given files, and nothing of the machine's own tools.
func hookJob(t *testing.T, files ...string) string {
	t.Helper()
	for _, n := range []string{"SILO_URL", "GOCACHEPROG", "GRADLE_USER_HOME", "GRADLE_RO_DEP_CACHE", "RUSTC_WRAPPER", "SCCACHE_WEBDAV_ENDPOINT",
		"TURBO_API", "TURBO_TOKEN", "TURBO_TEAM", "TURBO_TEAMID", "SILO_DB_SOCKET", "SILO_DB_LEASE", "SILO_ENV", "SILO_GO_CACHE_READONLY", "SILO_GO_CACHE_STATS", "SILO_GO_TRIMPATH", "GOFLAGS",
		"SILO_GO_PROXY", "SILO_NPM_PROXY", "GOPROXY", "npm_config_registry", "NPM_CONFIG_REGISTRY", "BUN_INSTALL_REGISTRY", "YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST"} {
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

// dockerArgv runs a job script that uses `silo hook docker-args` and returns the arguments a docker in PATH got
// after "run", and what the token variables were for it.
func dockerArgv(t *testing.T, script string, args ...string) (argv []string, out, errs string) {
	t.Helper()
	return hookArgv(t, "docker-args", script, args...)
}

// hookArgv is dockerArgv for the hook command cmd. The first argument of docker is left out.
func hookArgv(t *testing.T, cmd, script string, args ...string) (argv []string, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	cmdHook(append([]string{cmd}, args...), &o, &e)
	bin := t.TempDir()
	fake := "#!/bin/sh\nshift\nprintf '%s\\0' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "silo"), []byte("#!/bin/sh\nprintf '%s' \"$HOOK_OUT\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-euc", script)
	c.Env = append(os.Environ(), "HOOK_OUT="+o.String(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := c.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, o.String())
	}
	if n := strings.Count(o.String(), "\n"); n > 1 || o.Len() > 0 && n != 1 {
		t.Errorf("want one line: %q", o.String())
	}
	if strings.Contains(o.String()+e.String(), hookToken) {
		t.Errorf("the token is printed:\n%s%s", o.String(), e.String())
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), o.String(), e.String()
}

const (
	dockerSet  = `eval "set -- $(silo hook docker-args)"; docker run "$@" image 'a  b' '$HOME'`
	dockerEval = `eval "docker run $(silo hook docker-args) image 'a  b' '\$HOME'"`
)

func TestHookDockerArgsEveryLanguage(t *testing.T) {
	hookJob(t, "go.mod", "Cargo.toml", "turbo.json", "build.gradle")
	url, ro := cacheServer(t), t.TempDir()
	bin := fakeExe(t, filepath.Join(t.TempDir(), "it's my tools", "silo"))
	want := []string{
		"-v", bin + ":/usr/local/bin/silo:ro", "-e", "SILO_URL=" + url, "-e", "CI_JOB_TOKEN",
		"-e", "GOCACHEPROG=/usr/local/bin/silo gocacheprog", "-e", "SILO_GO_CACHE_DIR=/tmp/silo-gocache",
		"-v", ro + ":/gradle-ro:ro", "-e", "GRADLE_RO_DEP_CACHE=/gradle-ro",
		"-e", "SCCACHE_WEBDAV_ENDPOINT=" + url + "/sccache", "-e", "SCCACHE_WEBDAV_USERNAME=silo", "-e", "SCCACHE_WEBDAV_PASSWORD=" + hookToken,
		"-e", "TURBO_API=" + url, "-e", "TURBO_TEAM=silo", "-e", "TURBO_TOKEN=" + hookToken,
		"image", "a  b", "$HOME",
	}
	for _, script := range []string{dockerSet, dockerEval} {
		got, out, _ := dockerArgv(t, script, "--server", url+"/", "--silo-bin", bin, "--gradle-ro-cache", ro)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s\ngot  %q\nwant %q", script, got, want)
		}
		if !strings.Contains(out, `-e TURBO_TOKEN="${CI_JOB_TOKEN}"`) {
			t.Errorf("%s", out)
		}
	}
}

// With the runner's pre_build_script the job's environment is hook env's own work.
func TestHookDockerArgsAfterHookEnv(t *testing.T) {
	hookJob(t, "go.mod", "Cargo.toml", "turbo.json", "build.gradle")
	url, ro := cacheServer(t), t.TempDir()
	bin := fakeExe(t, filepath.Join(t.TempDir(), "silo"))
	hookGradleRO = ro
	vars := []string{"GOCACHEPROG", "SCCACHE_WEBDAV_ENDPOINT", "SCCACHE_WEBDAV_PASSWORD", "TURBO_API", "TURBO_TEAM", "TURBO_TOKEN", "GRADLE_RO_DEP_CACHE"}
	env, _, _ := evalHook(t, []string{"env", "--server", url, "--silo-bin", bin}, vars...)
	for k, v := range env {
		t.Setenv(k, v)
	}
	argv, _, _ := dockerArgv(t, dockerSet, "--server", url, "--silo-bin", bin)
	got := strings.Join(argv, "\n")
	for _, want := range []string{"GOCACHEPROG=/usr/local/bin/silo gocacheprog", "SCCACHE_WEBDAV_ENDPOINT=" + url + "/sccache", "TURBO_API=" + url, ro + ":/gradle-ro:ro"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	// docker reads them from its environment, so the token is not in its command line either
	if !strings.Contains(got, "-e\nTURBO_TOKEN\n") || !strings.Contains(got, "-e\nSCCACHE_WEBDAV_PASSWORD\n") || strings.Contains(got, hookToken) {
		t.Errorf("%s", got)
	}
}

func TestHookDockerArgsFlags(t *testing.T) {
	hookJob(t, "go.mod")
	bin := fakeExe(t, filepath.Join(t.TempDir(), "silo"))
	cache := filepath.Join(t.TempDir(), "go cache")
	base := []string{"--server", "http://silo:1", "--silo-bin", bin}
	t.Setenv("SILO_GO_CACHE_STATS", "1")
	argv, _, _ := dockerArgv(t, dockerSet, append(base, "--container-silo", "/opt/my silo", "--container-go-cache", "/c", "--go-cache-dir", cache, "--read-only")...)
	want := []string{"-v", bin + ":/opt/my silo:ro", "-e", "SILO_URL=http://silo:1", "-e", "CI_JOB_TOKEN", "-e", "GOCACHEPROG='/opt/my silo' gocacheprog",
		"-v", cache + ":/c", "-e", "SILO_GO_CACHE_DIR=/c", "-e", "SILO_GO_CACHE_READONLY=1", "-e", "SILO_GO_CACHE_STATS=1", "-e", "CI_JOB_ID", "image", "a  b", "$HOME"}
	if strings.Join(argv, "\n") != strings.Join(want, "\n") {
		t.Errorf("got  %q\nwant %q", argv, want)
	}
	if fi, err := os.Stat(cache); err != nil || !fi.IsDir() {
		t.Errorf("docker would make the directory for root: %v", err)
	}
	// docker refuses these, and the job would stop
	_, out, errs := dockerArgv(t, dockerSet, append(base, "--container-silo", "silo", "--container-go-cache", "/a:b")...)
	if !strings.Contains(out, bin+":/usr/local/bin/silo:ro") || !strings.Contains(out, "SILO_GO_CACHE_DIR=/tmp/silo-gocache") || strings.Count(errs, "hook_container_path_ignored") != 2 {
		t.Errorf("%s%s", out, errs)
	}
}

func TestHookDockerArgsFailsOpen(t *testing.T) {
	for name, args := range map[string][]string{
		"no server": nil, "no token": {"--server", "http://silo:1", "--token", ""}, "not a URL": {"--server", "silo; rm -rf /"},
		"bad flag": {"--server", "http://silo:1", "--nope"}, "help": {"--help"},
	} {
		hookJob(t, "go.mod")
		if argv, out, _ := dockerArgv(t, dockerSet, args...); out != "" || len(argv) != 3 {
			t.Errorf("%s: %q", name, argv)
		}
	}

	// a mount or a GOCACHEPROG that can not work would stop the container or the build
	hookJob(t, "go.mod", "Cargo.toml", "build.gradle")
	colon := fakeExe(t, filepath.Join(t.TempDir(), "a:b", "silo"))
	dead := httptest.NewServer(http.NotFoundHandler())
	defer dead.Close()
	for _, bin := range []string{"/no/such/silo", colon} {
		_, out, errs := dockerArgv(t, dockerSet, "--server", dead.URL, "--silo-bin", bin, "--gradle-ro-cache", filepath.Dir(colon))
		if out != "-e SILO_URL="+dead.URL+" -e CI_JOB_TOKEN\n" {
			t.Errorf("%s", out)
		}
		for _, want := range []string{"hook_silo_binary_unusable", "hook_gradle_ro_skipped", "hook_sccache_skipped"} {
			if !strings.Contains(errs, want) {
				t.Errorf("no %s in %s", want, errs)
			}
		}
	}
	oldOS := hookGOOS
	defer func() { hookGOOS = oldOS }()
	self, _ := os.Executable()
	for goos, mounted := range map[string]bool{"linux": true, "darwin": false} {
		hookGOOS = goos
		if _, out, _ := dockerArgv(t, dockerSet, "--server", dead.URL); strings.Contains(out, self) != mounted || strings.Contains(out, "GOCACHEPROG") != mounted {
			t.Errorf("%s: %s", goos, out)
		}
	}
}

func TestHookDockerArgsLeavesTheJobsOwnCachesAlone(t *testing.T) {
	hookJob(t, "go.mod", "Cargo.toml", "turbo.json")
	url := cacheServer(t)
	bin := fakeExe(t, filepath.Join(t.TempDir(), "silo"))
	t.Setenv("GOCACHEPROG", "mine")
	t.Setenv("SCCACHE_WEBDAV_ENDPOINT", "http://own")
	t.Setenv("TURBO_TOKEN", "own")
	_, out, _ := dockerArgv(t, dockerSet, "--server", url, "--silo-bin", bin)
	if want := "-v " + bin + ":/usr/local/bin/silo:ro -e SILO_URL=" + url + " -e CI_JOB_TOKEN\n"; out != want {
		t.Errorf("%swant %s", out, want)
	}
}

func TestGoCacheStatsLine(t *testing.T) {
	hookJob(t)
	var b bytes.Buffer
	logGoCacheStats(&b, buildcache.GoCacheProgStats{L1Hits: 420, L2Hits: 180, Misses: 12, Uploaded: 12, BytesUp: 1468006})
	var line map[string]any
	if err := json.Unmarshal(b.Bytes(), &line); err != nil || strings.Count(b.String(), "\n") != 1 {
		t.Fatalf("%v: %q", err, b.String())
	}
	for k, want := range map[string]any{"message": "gocacheprog_stats", "logger": "gocacheprog", "request_id": "77", "service": "silo", "level": "INFO",
		"summary": "silo gocacheprog: 420 local hits, 180 remote hits, 12 misses, 12 uploaded (1.4 MiB)", "local_hits": 420.0, "remote_hits": 180.0, "bytes_up": 1468006.0} {
		if line[k] != want {
			t.Errorf("%s = %v, want %v", k, line[k], want)
		}
	}
}

// answering is a server that gives status on path and 404 elsewhere, and counts what it is asked.
func answering(t *testing.T, path string, status int) (string, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(ts.Close)
	return ts.URL, &asked
}

func TestHookGoProxy(t *testing.T) {
	const silo = "http://silo:1"
	for name, c := range map[string]struct {
		path   string
		status int
		used   bool
	}{
		"athens": {"/healthz", 200, true}, "no health route": {"/", 200, true}, "redirect": {"/healthz", 302, true},
		"unhealthy": {"/healthz", 503, false}, "not a proxy": {"/x", 200, false},
	} {
		t.Run(name, func(t *testing.T) {
			hookJob(t, "go.mod")
			url, _ := answering(t, c.path, c.status)
			want := ""
			if c.used {
				want = url + "|https://proxy.golang.org,direct"
			}
			got, _, errs := evalHook(t, []string{"env", "--server", silo, "--go-proxy", url + "/"}, "GOPROXY")
			if got["GOPROXY"] != want || strings.Contains(errs, "hook_proxy_skipped") == c.used {
				t.Errorf("GOPROXY = %q, want %q; %s", got["GOPROXY"], want, errs)
			}
			argv, _, _ := dockerArgv(t, dockerSet, "--server", silo, "--go-proxy", url)
			if slices.Contains(argv, "GOPROXY="+url+"|https://proxy.golang.org,direct") != c.used {
				t.Errorf("docker-args: %q", argv)
			}
		})
	}
}

// Go must go on to the next proxy when this one breaks in the middle of the job, which it does not do after a ",".
func TestHookGoProxyFallsBackOnAnyError(t *testing.T) {
	var asked atomic.Int32
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.NotFound(w, nil)
	}))
	defer next.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }))
	defer broken.Close()
	list := strings.Replace(goProxyList(broken.URL), "https://proxy.golang.org,direct", next.URL, 1)
	c := exec.Command("go", "list", "-m", "example.com/none@v1.0.0")
	c.Dir = t.TempDir()
	c.Env = append(os.Environ(), "GOPROXY="+list, "GOMODCACHE="+t.TempDir(), "GOFLAGS=-modcacherw", "GOPRIVATE=", "GONOPROXY=", "GOWORK=off", "GOTOOLCHAIN=local")
	if out, _ := c.CombinedOutput(); asked.Load() == 0 {
		t.Errorf("go did not ask the next proxy of %s: %s", list, out)
	}
}

func TestHookNpmProxy(t *testing.T) {
	vars := []string{"npm_config_registry", "YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST", "BUN_INSTALL_REGISTRY", "GOPROXY"}
	for _, marker := range []string{"package.json", "bun.lock", "bun.lockb", "yarn.lock", "pnpm-lock.yaml", "package-lock.json"} {
		hookJob(t, marker)
		url, _ := answering(t, "/-/ping", 200)
		t.Setenv("SILO_URL", "http://silo:1")
		t.Setenv("SILO_NPM_PROXY", url)
		got, _, _ := evalHook(t, []string{"env"}, vars...)
		argv, _, _ := dockerArgv(t, dockerSet)
		for name, want := range map[string]string{"npm_config_registry": url, "YARN_NPM_REGISTRY_SERVER": url, "BUN_INSTALL_REGISTRY": url,
			"YARN_UNSAFE_HTTP_WHITELIST": "127.0.0.1" /* else Yarn 2 and later stop */, "GOPROXY": ""} {
			if got[name] != want {
				t.Errorf("%s: %s = %q, want %q", marker, name, got[name], want)
			}
			if want != "" && !slices.Contains(argv, name+"="+want) {
				t.Errorf("%s: docker-args has no %s: %q", marker, name, argv)
			}
		}
	}
	hookJob(t, "package.json")
	url, _ := answering(t, "/-/ping", 500)
	if _, out, errs := evalHook(t, []string{"env", "--server", "http://silo:1", "--npm-proxy", url}); out != "" || !strings.Contains(errs, "hook_proxy_skipped") {
		t.Errorf("a broken proxy: %q %s", out, errs)
	}
	if _, out, errs := evalHook(t, []string{"env", "--server", "http://silo:1", "--npm-proxy", "verdaccio:4873"}); out != "" || !strings.Contains(errs, "hook_bad_proxy_url") {
		t.Errorf("not a URL: %q %s", out, errs)
	}
}

func TestHookProxiesLeaveTheJobsOwnSettingsAlone(t *testing.T) {
	npm, npmAsked := answering(t, "/-/ping", 200)
	goProxy, goAsked := answering(t, "/healthz", 200)
	args := []string{"--server", "http://silo:1", "--npm-proxy", npm, "--go-proxy", goProxy, "--silo-bin", "/no/such/silo"}
	check := func(name string, not ...string) {
		t.Helper()
		_, env, _ := evalHook(t, append([]string{"env"}, args...))
		_, docker, _ := dockerArgv(t, dockerSet, args...)
		for _, n := range not {
			if strings.Contains(env, n+"=") || strings.Contains(docker, n+"=") {
				t.Errorf("%s: replaced %s:\n%s%s", name, n, env, docker)
			}
		}
	}
	for own, not := range map[string][]string{
		"GOPROXY": {"GOPROXY"}, "npm_config_registry": {"npm_config_registry"}, "NPM_CONFIG_REGISTRY": {"npm_config_registry"},
		"BUN_INSTALL_REGISTRY": {"BUN_INSTALL_REGISTRY"}, "YARN_NPM_REGISTRY_SERVER": {"YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST"},
		"YARN_UNSAFE_HTTP_WHITELIST": {"YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST"},
	} {
		hookJob(t, "go.mod", "package.json")
		goAsked.Store(0)
		t.Setenv(own, "own.example.com")
		check(own, not...)
		if own == "GOPROXY" && goAsked.Load() != 0 {
			t.Error("asked a proxy that is not used")
		}
	}
	// the variables would win over a registry in the project's files, and its private packages would be gone
	all := []string{"npm_config_registry", "YARN_NPM_REGISTRY_SERVER", "BUN_INSTALL_REGISTRY"}
	for file, text := range map[string]string{".npmrc": "a=b\nregistry=https://npm.example.com/\n", ".yarnrc": "registry \"https://npm.example.com\"\n",
		".yarnrc.yml": "npmRegistryServer: https://npm.example.com\n", "bunfig.toml": "[install]\nregistry = \"https://npm.example.com\"\n"} {
		dir := hookJob(t, "package.json")
		os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644)
		npmAsked.Store(0)
		check(file, all...)
		if npmAsked.Load() != 0 {
			t.Errorf("%s: asked a proxy that is not used", file)
		}
	}
	// one of a scope is no reason: npm goes on to use it
	dir := hookJob(t, "package.json")
	os.WriteFile(filepath.Join(dir, ".npmrc"), []byte("#registry=https://x\n@acme:registry=https://npm.example.com/\n"), 0o644)
	if _, out, _ := evalHook(t, append([]string{"env"}, args...)); !strings.Contains(out, "npm_config_registry") {
		t.Errorf("a scope's registry turned the proxy off: %q", out)
	}
}

// With the runner's pre_build_script the job's environment is hook env's own work, and the container needs it too.
func TestHookDockerArgsForwardsTheProxiesAfterHookEnv(t *testing.T) {
	hookJob(t, "go.mod", "package.json")
	npm, _ := answering(t, "/-/ping", 200)
	goProxy, _ := answering(t, "/healthz", 200)
	args := []string{"--server", "http://silo:1", "--npm-proxy", npm, "--go-proxy", goProxy}
	vars := []string{"GOPROXY", "npm_config_registry", "YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST", "BUN_INSTALL_REGISTRY"}
	env, _, _ := evalHook(t, append([]string{"env"}, args...), vars...)
	for k, v := range env {
		t.Setenv(k, v)
	}
	argv, _, _ := dockerArgv(t, dockerSet, args...)
	for _, v := range vars {
		if env[v] == "" || !slices.Contains(argv, v+"="+env[v]) {
			t.Errorf("no %s=%s in %q", v, env[v], argv)
		}
	}
}

// Three servers that take the connection and never answer cost a job one timeout, not three.
func TestHookAsksAllServersAtOnce(t *testing.T) {
	hookJob(t, "go.mod", "Cargo.toml", "package.json")
	stop := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer hang.Close()
	defer close(stop)
	for _, cmd := range []string{"env", "docker-args"} {
		var out, errb bytes.Buffer
		start := time.Now()
		cmdHook([]string{cmd, "--server", hang.URL, "--go-proxy", hang.URL, "--npm-proxy", hang.URL}, &out, &errb)
		if d := time.Since(start); d > hookProbeTimeout*18/10 {
			t.Errorf("%s took %s", cmd, d)
		}
		if n := strings.Count(errb.String(), "hook_proxy_skipped"); n != 2 || !strings.Contains(errb.String(), "hook_sccache_skipped") || strings.Contains(out.String(), "registry") {
			t.Errorf("%s: %s%s", cmd, out.String(), errb.String())
		}
	}
}

func TestHookTrimpath(t *testing.T) {
	const silo = "http://silo:1"
	bin := fakeExe(t, filepath.Join(t.TempDir(), "silo"))
	for name, c := range map[string]struct {
		file, env, own string
		flag           []string
		want           string // GOFLAGS of the job and of the container; "" when none is set
		noExport       bool   // hook env has nothing to change
	}{
		"off by default":      {file: "go.mod", own: "-mod=readonly", want: "", noExport: true},
		"flag":                {file: "go.mod", flag: []string{"--trimpath"}, want: "-trimpath"},
		"variable":            {file: "go.mod", env: "1", want: "-trimpath"},
		"variable is 0":       {file: "go.mod", env: "0", want: "", noExport: true},
		"flag over variable":  {file: "go.mod", env: "1", flag: []string{"--trimpath=false"}, want: "", noExport: true},
		"keeps the job's own": {file: "go.mod", env: "1", own: "-mod=readonly -tags=a,b", want: "-mod=readonly -tags=a,b -trimpath"},
		"already there":       {file: "go.mod", env: "1", own: "-trimpath -mod=readonly", want: "-trimpath -mod=readonly", noExport: true},
		"the job says no":     {file: "go.mod", env: "1", own: "-trimpath=false", want: "-trimpath=false", noExport: true},
		"another flag's name": {file: "go.mod", env: "1", own: "-tags=x-trimpath", want: "-tags=x-trimpath -trimpath"},
		"no Go":               {file: "package.json", env: "1", own: "-mod=readonly", want: "", noExport: true},
		"own quotes survive":  {file: "go.mod", env: "1", own: `'-ldflags=-s -w'`, want: `'-ldflags=-s -w' -trimpath`},
	} {
		t.Run(name, func(t *testing.T) {
			hookJob(t, c.file)
			t.Setenv("SILO_GO_TRIMPATH", c.env)
			t.Setenv("GOFLAGS", c.own)
			args := append([]string{"--server", silo, "--silo-bin", bin}, c.flag...)
			got, out, _ := evalHook(t, append([]string{"env"}, args...), "GOFLAGS")
			if c.noExport {
				if strings.Contains(out, "GOFLAGS") {
					t.Errorf("env exports GOFLAGS:\n%s", out)
				}
			} else if got["GOFLAGS"] != c.want {
				t.Errorf("env: GOFLAGS = %q, want %q", got["GOFLAGS"], c.want)
			}
			argv, _, _ := dockerArgv(t, dockerSet, args...)
			var flags []string
			for _, a := range argv {
				if v, ok := strings.CutPrefix(a, "GOFLAGS="); ok {
					flags = append(flags, v)
				}
			}
			if c.want == "" && flags != nil || c.want != "" && !slices.Equal(flags, []string{c.want}) {
				t.Errorf("docker-args: GOFLAGS = %q, want %q", flags, c.want)
			}
		})
	}
}

// The flag is there for this: two checkouts of one commit get the same cache entries.
func TestHookTrimpathSharesTheGoCacheBetweenDirectories(t *testing.T) {
	built := func(flags []string) bool {
		cache := t.TempDir()
		var out []byte
		for range 2 {
			dir := hookJob(t, "go.mod")
			os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/m\n\ngo 1.24\n"), 0o644)
			os.WriteFile(filepath.Join(dir, "m.go"), []byte("package m\n\nfunc F() int { return 1 }\n"), 0o644)
			env, _, _ := evalHook(t, append([]string{"env", "--server", "http://silo:1", "--silo-bin", "/no/such/silo"}, flags...), "GOFLAGS")
			c := exec.Command("go", "build", "-v", ".")
			c.Dir = dir
			c.Env = append(os.Environ(), "GOFLAGS="+env["GOFLAGS"], "GOCACHE="+cache, "GOWORK=off", "GOTOOLCHAIN=local")
			var err error
			if out, err = c.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		}
		return strings.Contains(string(out), "example.com/m") // -v names what is compiled, not what comes from the cache
	}
	if !built(nil) {
		t.Error("the second directory had hits without -trimpath: the flag has no use")
	}
	if built([]string{"--trimpath"}) {
		t.Error("the second directory was compiled again with --trimpath")
	}
}

// As in the documentation, with an argument after them that must arrive as it is.
const buildxSet = `eval "set -- $(silo hook buildx-args)" && docker buildx build "$@" 'a  b'`

func buildxWant(goProxy, npm string) []string {
	want := []string{"build"}
	if goProxy != "" {
		want = append(want, "--build-arg", "GOPROXY="+goProxy+"|https://proxy.golang.org,direct")
	}
	if npm != "" {
		want = append(want, "--build-arg", "npm_config_registry="+npm, "--build-arg", "BUN_INSTALL_REGISTRY="+npm, "--build-arg", "YARN_NPM_REGISTRY_SERVER="+npm)
		if strings.HasPrefix(npm, "http://") {
			want = append(want, "--build-arg", "YARN_UNSAFE_HTTP_WHITELIST=127.0.0.1")
		}
	}
	return append(want, "a  b")
}

func TestHookBuildxArgs(t *testing.T) {
	npm, _ := answering(t, "/-/ping", 200)
	goProxy, _ := answering(t, "/healthz", 200)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, c := range map[string]struct {
		args            []string
		wantGo, wantNpm string
	}{
		"both":            {[]string{"--go-proxy", goProxy + "/", "--npm-proxy", npm + "/"}, goProxy, npm},
		"go":              {[]string{"--go-proxy", goProxy}, goProxy, ""},
		"npm":             {[]string{"--npm-proxy", npm}, "", npm},
		"go is down":      {[]string{"--go-proxy", down.URL, "--npm-proxy", npm}, "", npm},
		"npm is down":     {[]string{"--go-proxy", goProxy, "--npm-proxy", down.URL}, goProxy, ""},
		"npm is no URL":   {[]string{"--go-proxy", goProxy, "--npm-proxy", "verdaccio:4873"}, goProxy, ""},
		"npm credentials": {[]string{"--go-proxy", goProxy, "--npm-proxy", strings.Replace(npm, "//", "//ci:s3cret@", 1)}, goProxy, ""},
		"token in a path": {[]string{"--go-proxy", goProxy + "/" + hookToken, "--npm-proxy", npm}, "", npm},
	} {
		t.Run(name, func(t *testing.T) {
			hookJob(t) // no go.mod or package.json: a monorepo has them further down
			argv, out, errs := hookArgv(t, "buildx-args", buildxSet, c.args...)
			if want := buildxWant(c.wantGo, c.wantNpm); !slices.Equal(argv, want) {
				t.Errorf("got  %q\nwant %q\n%s", argv, want, errs)
			}
			if strings.Contains(out+errs, "s3cret") {
				t.Errorf("shows the password: %s%s", out, errs)
			}
			// neither a pool server nor a token is needed
			t.Setenv("CI_JOB_TOKEN", "")
			os.Unsetenv("CI_JOB_TOKEN")
			os.Unsetenv("SILO_URL")
			if name != "token in a path" {
				var again, errb bytes.Buffer
				cmdHook(append([]string{"buildx-args"}, c.args...), &again, &errb)
				if again.String() != out {
					t.Errorf("without a token: %q, with one: %q", again.String(), out)
				}
			}
		})
	}
}

func TestHookBuildxArgsOverTLS(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ts.Close()
	old := http.DefaultTransport
	http.DefaultTransport = ts.Client().Transport
	defer func() { http.DefaultTransport = old }()
	hookJob(t)
	if argv, _, errs := hookArgv(t, "buildx-args", buildxSet, "--npm-proxy", ts.URL); !slices.Equal(argv, buildxWant("", ts.URL)) {
		t.Errorf("%q %s", argv, errs)
	}
}

// With the runner's pre_build_script GOPROXY and the like are set already, but no build sees the job's environment.
func TestHookBuildxArgsAfterHookEnv(t *testing.T) {
	hookJob(t, "go.mod", "package.json")
	npm, _ := answering(t, "/-/ping", 200)
	goProxy, _ := answering(t, "/healthz", 200)
	t.Setenv("SILO_GO_PROXY", goProxy)
	t.Setenv("SILO_NPM_PROXY", npm)
	vars := []string{"GOPROXY", "npm_config_registry", "YARN_NPM_REGISTRY_SERVER", "YARN_UNSAFE_HTTP_WHITELIST", "BUN_INSTALL_REGISTRY"}
	env, _, _ := evalHook(t, []string{"env", "--server", "http://silo:1"}, vars...)
	for _, k := range vars {
		if env[k] == "" {
			t.Fatalf("hook env did not set %s", k)
		}
		t.Setenv(k, env[k])
	}
	if argv, _, errs := hookArgv(t, "buildx-args", buildxSet); !slices.Equal(argv, buildxWant(goProxy, npm)) {
		t.Errorf("%q %s", argv, errs)
	}
}

func TestHookBuildxArgsKeepsTheProjectsRegistry(t *testing.T) {
	npm, asked := answering(t, "/-/ping", 200)
	goProxy, _ := answering(t, "/healthz", 200)
	for file, text := range map[string]string{".npmrc": "registry=https://npm.example.com/\n", ".yarnrc": "registry \"https://npm.example.com\"\n",
		".yarnrc.yml": "npmRegistryServer: https://npm.example.com\n", "bunfig.toml": "[install]\nregistry = \"https://npm.example.com\"\n"} {
		dir := hookJob(t)
		os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644)
		t.Setenv("CI_PROJECT_DIR", "")
		argv, _, _ := hookArgv(t, "buildx-args", buildxSet, "--dir", dir, "--go-proxy", goProxy, "--npm-proxy", npm)
		if !slices.Equal(argv, buildxWant(goProxy, "")) || asked.Load() != 0 {
			t.Errorf("%s: %q", file, argv)
		}
	}
}

func TestHookBuildxArgsPrintsNothingWithoutAProxy(t *testing.T) {
	hookJob(t, "go.mod", "package.json")
	t.Setenv("GOPROXY", "https://ci:s3cret@goproxy.example.com") // the job's own is not for the image history
	for _, args := range [][]string{nil, {"--nope"}, {"--help"}} {
		argv, out, errs := hookArgv(t, "buildx-args", buildxSet, args...)
		if out != "" || !slices.Equal(argv, buildxWant("", "")) || strings.Contains(errs, "hook_unknown_command") {
			t.Errorf("%v: %q %q %s", args, out, argv, errs)
		}
	}
}

func TestHookBuildxArgsAsksBothProxiesAtOnce(t *testing.T) {
	hookJob(t)
	stop := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer hang.Close()
	defer close(stop)
	var out, errb bytes.Buffer
	start := time.Now()
	cmdHook([]string{"buildx-args", "--go-proxy", hang.URL, "--npm-proxy", hang.URL}, &out, &errb)
	if d := time.Since(start); d > hookProbeTimeout*18/10 {
		t.Errorf("took %s", d)
	}
	if out.Len() != 0 || strings.Count(errb.String(), "hook_proxy_skipped") != 2 {
		t.Errorf("%q %s", out.String(), errb.String())
	}
}
