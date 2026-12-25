package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/db"
	"github.com/your-moon/silo/internal/gradlehome"
)

const (
	hookProbeTimeout   = time.Second // of all probes together: they run at the same time
	hookReleaseTimeout = 15 * time.Second
)

// Where a host keeps these unless told otherwise; variables for the tests.
var (
	hookGradleRO = "/var/lib/silo/gradle-ro/current"
	hookDBSocket = "/run/silo/db.sock"
	hookGOOS     = runtime.GOOS
)

const hookWant = "silo hook env|docker-args|buildx-args|post-build"

// cmdHook is `silo hook env|post-build`, which a runner calls around every job of every project, and `silo hook
// docker-args` and `silo hook buildx-args`, which a job calls for the containers and image builds it starts itself.
// It returns no error, whatever happens: a job must not fail because of its cache.
func cmdHook(args []string, stdout, stderr io.Writer) {
	log := hookLogger(stderr)
	if len(args) == 0 {
		log.Error("hook_usage", "want", hookWant)
		return
	}
	switch args[0] {
	case "env":
		hookEnv(args[1:], stdout, stderr, log)
	case "docker-args":
		hookDockerArgs(args[1:], stdout, stderr, log)
	case "buildx-args":
		hookBuildxArgs(args[1:], stdout, stderr, log)
	case "post-build":
		hookPostBuild(args[1:], stderr, log)
	default:
		log.Error("hook_unknown_command", "command", args[0], "want", hookWant)
	}
}

func hookLogger(w io.Writer) *slog.Logger { return jobLogger(w, "hook") }

// jobLogger writes one JSON object per line: constant message, values in fields, never a token.
func jobLogger(w io.Writer, name string) *slog.Logger {
	or := func(name, def string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return def
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "@timestamp"
		case slog.MessageKey:
			a.Key = "message"
		}
		return a
	}})
	return slog.New(h).With("service", "silo", "env", or("SILO_ENV", "unknown"), "logger", name, "request_id", or("CI_JOB_ID", "none"))
}

// shellEnv collects `export` lines. They are printed together at the end, so a job never evals half of them.
type shellEnv struct{ lines []string }

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (e *shellEnv) set(name, value string) { e.raw(name, shellQuote(value)) }
func (e *shellEnv) raw(name, expr string)  { e.lines = append(e.lines, "export "+name+"="+expr) }

// hookOpts is what env and docker-args both work from: their flags, and what the job is.
type hookOpts struct {
	dir, base                        string
	token, ciToken                   string
	siloBin, gradleRO, goCacheDir    string
	readOnly, trimpath               bool
	isGo, isGradle, isCargo, isTurbo bool
	isJS                             bool

	afterEnv          bool   // docker-args: the job's environment may be the work of hook env
	goProxy, npmProxy string // URLs of the LAN's package proxies; after probe only those to use
	sccacheErr        error  // after probe: why sccache can not use the server
}

// jobSet reports whether the job itself has set the variable name. For docker-args the value that hook env would
// give it does not count.
func (o hookOpts) jobSet(name, ours string) bool {
	v := os.Getenv(name)
	return v != "" && !(o.afterEnv && v == ours)
}

// tokenExpr is the token as a shell word. The job's shell has CI_JOB_TOKEN: that value itself is never printed.
func (o hookOpts) tokenExpr() string {
	if o.token == o.ciToken {
		return `"${CI_JOB_TOKEN}"`
	}
	return shellQuote(o.token)
}

// proxyFlags defines the flags that buildx-args shares with the others: the work tree and the package proxies.
func (o *hookOpts) proxyFlags(fs *flag.FlagSet) {
	defDir := os.Getenv("CI_PROJECT_DIR")
	if defDir == "" {
		defDir = "."
	}
	fs.StringVar(&o.dir, "dir", defDir, "the job's work tree, whose files say which tools it uses (default $CI_PROJECT_DIR)")
	fs.StringVar(&o.goProxy, "go-proxy", os.Getenv("SILO_GO_PROXY"), "Go module proxy on the LAN, such as Athens, used when it answers (default $SILO_GO_PROXY)")
	fs.StringVar(&o.npmProxy, "npm-proxy", os.Getenv("SILO_NPM_PROXY"), "npm registry proxy on the LAN, such as Verdaccio, used when it answers (default $SILO_NPM_PROXY)")
}

func trimURL(u string) string { return strings.TrimRight(strings.TrimSpace(u), "/") }

// parseHook reads the flags, those that extra defines too. ok is false when there is nothing to print.
func parseHook(name string, args []string, stderr io.Writer, log *slog.Logger, extra func(fs *flag.FlagSet)) (o hookOpts, ok bool) {
	fs := flag.NewFlagSet("hook "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	o.proxyFlags(fs)
	server := fs.String("server", os.Getenv("SILO_URL"), "pool server URL (default $SILO_URL; empty: print nothing)")
	// The default is not given to the flag package: it would print the token in the usage.
	tokenFlag := fs.String("token", "", "job token (default $CI_JOB_TOKEN; empty: print nothing)")
	fs.StringVar(&o.siloBin, "silo-bin", "", "silo binary the job runs as its GOCACHEPROG (default this executable)")
	fs.StringVar(&o.gradleRO, "gradle-ro-cache", "", "read-only Gradle dependency cache (default "+hookGradleRO+" if present)")
	fs.StringVar(&o.goCacheDir, "go-cache-dir", "", "local Go cache directory of silo gocacheprog (sets SILO_GO_CACHE_DIR; docker-args mounts it)")
	fs.BoolVar(&o.readOnly, "read-only", false, "read the Go cache without uploading to it (sets SILO_GO_CACHE_READONLY=1)")
	fs.BoolVar(&o.trimpath, "trimpath", envTrue("SILO_GO_TRIMPATH"), "add -trimpath to GOFLAGS, so that hosts and checkout directories share Go cache entries; breaks tests that open files next to runtime.Caller (default $SILO_GO_TRIMPATH)")
	if extra != nil {
		extra(fs)
	}
	if fs.Parse(args) != nil {
		return o, false // the flag package has said what is wrong
	}
	o.ciToken = os.Getenv("CI_JOB_TOKEN")
	o.token = o.ciToken
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			o.token = *tokenFlag
		}
	})
	o.base, o.goProxy, o.npmProxy = trimURL(*server), trimURL(o.goProxy), trimURL(o.npmProxy)
	if o.base == "" || o.token == "" {
		return o, false
	}
	if !httpURL(o.base) {
		log.Warn("hook_bad_server_url")
		return o, false
	}
	has := func(names ...string) bool {
		for _, n := range names {
			if fi, err := os.Stat(filepath.Join(o.dir, n)); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}
		return false
	}
	o.isGo = has("go.mod")
	o.isGradle = has("build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts")
	o.isCargo = has("Cargo.toml")
	o.isTurbo = has("turbo.json", "turbo.jsonc")
	o.isJS = has("package.json", "bun.lock", "bun.lockb", "yarn.lock", "pnpm-lock.yaml", "package-lock.json")
	if (o.isGo || o.isGradle) && o.token != o.ciToken {
		log.Warn("hook_token_not_used", "reason", "Go and Gradle read CI_JOB_TOKEN, which is not the --token given")
	}
	return o, true
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

// probe asks every server the work tree's tools would use, all at the same time, so that a job waits for the slowest
// one and not for their sum. A proxy that is not wanted or does not answer is an empty string afterwards.
func (o *hookOpts) probe(log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), hookProbeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	if o.isCargo && !o.jobSet("SCCACHE_WEBDAV_ENDPOINT", o.base+"/sccache") {
		wg.Go(func() { o.sccacheErr = hookProbe(ctx, o.base) })
	}
	o.probeProxies(ctx, &wg, log,
		o.isGo && o.goProxy != "" && !o.jobSet("GOPROXY", goProxyList(o.goProxy)),
		o.isJS && o.npmProxy != "" && !ownRegistry(log, o.dir))
	wg.Wait()
}

// probeProxies starts in wg a probe of each package proxy that is wanted. The URL of one that is not wanted or does
// not answer is an empty string once wg is done.
func (o *hookOpts) probeProxies(ctx context.Context, wg *sync.WaitGroup, log *slog.Logger, wantGo, wantNpm bool) {
	proxy := func(tool string, u *string, wanted bool, check func(context.Context, string) error) {
		if !wanted {
			*u = ""
			return
		}
		if !httpURL(*u) {
			log.Warn("hook_bad_proxy_url", "proxy", tool)
			*u = ""
			return
		}
		wg.Go(func() {
			if err := check(ctx, *u); err != nil {
				log.Warn("hook_proxy_skipped", "proxy", tool, "error", err.Error())
				*u = ""
			}
		})
	}
	proxy("go", &o.goProxy, wantGo, probeGoProxy)
	proxy("npm", &o.npmProxy, wantNpm, func(ctx context.Context, u string) error {
		_, err := probeURL(ctx, u+"/-/ping")
		return err
	})
}

// goProxyList is the GOPROXY value for a proxy. After a "|" Go goes on to the next one whatever the error; after a
// "," only when the module is not found, so that a proxy that restarts in the middle of a job would fail it.
func goProxyList(proxy string) string { return proxy + "|https://proxy.golang.org,direct" }

// probeGoProxy asks for Athens' health, or for the front page of a proxy that has no such route.
func probeGoProxy(ctx context.Context, u string) error {
	status, err := probeURL(ctx, u+"/healthz")
	if status == http.StatusNotFound {
		_, err = probeURL(ctx, u+"/")
	}
	return err
}

// probeURL fails unless u answers with a status from 200 to 399. A redirect is an answer and is not followed.
func probeURL(ctx context.Context, u string) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 399 {
		return resp.StatusCode, fmt.Errorf("the proxy answered with status %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

var registryLine = regexp.MustCompile(`(?m)^[ \t]*"?(registry|npmRegistryServer|unsafeHttpWhitelist)"?[ \t]*[=: \t]`)

// ownRegistry reports whether the project names a registry in its own files. The variables would win over those, and
// a private package would no longer be found.
func ownRegistry(log *slog.Logger, dir string) bool {
	for _, n := range []string{".npmrc", ".yarnrc", ".yarnrc.yml", "bunfig.toml"} {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err == nil && registryLine.Match(b) {
			log.Info("hook_npm_proxy_skipped", "already_set", n)
			return true
		}
	}
	return false
}

// proxyVars gives set the variables that point the package managers at the proxies that answered.
func (o hookOpts) proxyVars(set func(name, value string)) {
	if o.goProxy != "" {
		set("GOPROXY", goProxyList(o.goProxy))
	}
	if o.npmProxy == "" {
		return
	}
	// npm reads its variables in any case; the other spelling is as much the job's own setting.
	if !o.jobSet("npm_config_registry", o.npmProxy) && !o.jobSet("NPM_CONFIG_REGISTRY", o.npmProxy) {
		set("npm_config_registry", o.npmProxy)
	}
	if !o.jobSet("BUN_INSTALL_REGISTRY", o.npmProxy) {
		set("BUN_INSTALL_REGISTRY", o.npmProxy)
	}
	if o.jobSet("YARN_NPM_REGISTRY_SERVER", o.npmProxy) {
		return
	}
	// Yarn 2 and later stop at a registry without TLS whose host is not on this list.
	if u, err := url.Parse(o.npmProxy); err == nil && u.Scheme == "http" {
		allowed := os.Getenv("YARN_UNSAFE_HTTP_WHITELIST")
		if allowed == "" {
			allowed = u.Hostname()
		} else if !slices.Contains(strings.Split(allowed, ","), u.Hostname()) {
			return
		}
		set("YARN_UNSAFE_HTTP_WHITELIST", allowed)
	}
	set("YARN_NPM_REGISTRY_SERVER", o.npmProxy)
}

// trimpathFlags is the GOFLAGS value own with -trimpath. Without that flag Go hashes the directory of a package into
// the key of its cache entry, and every checkout directory has entries of its own. A -trimpath=false of the job stays.
func trimpathFlags(own string) string {
	for _, f := range strings.Fields(own) {
		if f == "-trimpath" || strings.HasPrefix(f, "-trimpath=") {
			return own
		}
	}
	return strings.TrimSpace(own + " -trimpath")
}

func hookEnv(args []string, stdout, stderr io.Writer, log *slog.Logger) {
	o, ok := parseHook("env", args, stderr, log, nil)
	if !ok {
		return
	}
	o.probe(log)
	var env shellEnv
	// silo gocacheprog and the Gradle init script read SILO_URL and CI_JOB_TOKEN themselves.
	if (o.isGo || o.isGradle) && os.Getenv("SILO_URL") != o.base {
		env.set("SILO_URL", o.base)
	}
	if o.isGo && o.trimpath {
		if own := os.Getenv("GOFLAGS"); trimpathFlags(own) != own {
			env.set("GOFLAGS", trimpathFlags(own))
		}
	}
	if o.isGo {
		hookGo(&env, log, o.siloBin, o.goCacheDir, o.readOnly)
	}
	if o.isGradle {
		hookGradle(&env, log, o.gradleRO)
	}
	if o.isCargo {
		hookCargo(&env, log, o)
	}
	if o.isTurbo {
		hookTurbo(&env, log, o.base, o.tokenExpr())
	}
	o.proxyVars(env.set)
	if len(env.lines) > 0 {
		_, _ = io.WriteString(stdout, strings.Join(env.lines, "\n")+"\n")
	}
}

// Where docker-args puts things in the container unless told otherwise.
const (
	containerSilo     = "/usr/local/bin/silo"
	containerGoCache  = "/tmp/silo-gocache"
	containerGradleRO = "/gradle-ro"
)

// dockerArgs collects `docker run` flags, printed as one line of shell words.
type dockerArgs struct{ words []string }

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func (d *dockerArgs) add(flag, value string) {
	if !plainWord.MatchString(value) {
		value = shellQuote(value)
	}
	d.words = append(d.words, flag, value)
}

func (d *dockerArgs) env(name, value string) { d.add("-e", name+"="+value) }

// secret passes the token on as name. Docker takes the value from its own environment when the job has it there
// under that name (silo hook env exports it so); otherwise the job's shell fills it in.
func (d *dockerArgs) secret(name string, o hookOpts) {
	if os.Getenv(name) == o.token {
		d.add("-e", name)
		return
	}
	d.words = append(d.words, "-e", name+"="+o.tokenExpr())
}

// hookDockerArgs prints the flags that give a container what hookEnv gives the job itself. The job's environment
// may be the work of hookEnv, so a variable that points at this server does not count as the job's own setting.
func hookDockerArgs(args []string, stdout, stderr io.Writer, log *slog.Logger) {
	var inSilo, inGoCache string
	o, ok := parseHook("docker-args", args, stderr, log, func(fs *flag.FlagSet) {
		fs.StringVar(&inSilo, "container-silo", containerSilo, "path the silo binary is mounted at in the container")
		fs.StringVar(&inGoCache, "container-go-cache", containerGoCache, "local Go cache directory in the container (sets SILO_GO_CACHE_DIR there)")
	})
	if !ok {
		return
	}
	o.afterEnv = true
	o.probe(log)
	inSilo = containerPath(log, "container-silo", inSilo, containerSilo)
	inGoCache = containerPath(log, "container-go-cache", inGoCache, containerGoCache)

	var d dockerArgs
	bin, err := dockerSiloBinary(o.siloBin)
	if err != nil {
		log.Warn("hook_silo_binary_unusable", "error", err.Error())
	} else {
		d.add("-v", bin+":"+inSilo+":ro")
	}
	d.env("SILO_URL", o.base)
	if o.ciToken != "" {
		d.add("-e", "CI_JOB_TOKEN")
	}
	if o.isGo && o.trimpath {
		d.env("GOFLAGS", trimpathFlags(os.Getenv("GOFLAGS"))) // also when the job has it: the container does not
	}
	if o.isGo && err == nil {
		dockerGo(&d, log, o, inSilo, inGoCache)
	}
	if o.isGradle {
		if ro := prepareGradle(log, o.gradleRO, os.Getenv("GRADLE_RO_DEP_CACHE"), hookGradleRO); ro != "" {
			if strings.Contains(ro, ":") {
				log.Warn("hook_gradle_ro_skipped", "error", errColon.Error())
			} else {
				d.add("-v", ro+":"+containerGradleRO+":ro")
				d.env("GRADLE_RO_DEP_CACHE", containerGradleRO)
			}
		}
	}
	if o.isCargo {
		dockerCargo(&d, log, o)
	}
	if o.isTurbo && (os.Getenv("TURBO_API") == o.base || !turboSet(log)) {
		d.env("TURBO_API", o.base)
		d.env("TURBO_TEAM", "silo")
		d.secret("TURBO_TOKEN", o)
	}
	o.proxyVars(d.env)
	_, _ = io.WriteString(stdout, strings.Join(d.words, " ")+"\n")
}

// hookBuildxArgs prints the --build-arg flags that point an image build at the package proxies. It needs no pool
// server and no token. It does not look for go.mod or package.json, which a monorepo has further down, as a build
// ignores an argument that no stage declares; nor at GOPROXY and the like in the job's environment, which are often
// the work of hookEnv and which no build sees.
func hookBuildxArgs(args []string, stdout, stderr io.Writer, log *slog.Logger) {
	var o hookOpts
	fs := flag.NewFlagSet("hook buildx-args", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o.proxyFlags(fs)
	if fs.Parse(args) != nil {
		return
	}
	o.goProxy, o.npmProxy = trimURL(o.goProxy), trimURL(o.npmProxy)
	// Build arguments stay readable in the history of the image.
	for tool, u := range map[string]*string{"go": &o.goProxy, "npm": &o.npmProxy} {
		if hasSecret(*u) {
			log.Warn("hook_proxy_skipped", "proxy", tool, "error", "its URL has credentials, which the image history would show")
			*u = ""
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookProbeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	o.probeProxies(ctx, &wg, log, o.goProxy != "", o.npmProxy != "" && !ownRegistry(log, o.dir))
	wg.Wait()

	var d dockerArgs
	arg := func(name, value string) { d.add("--build-arg", name+"="+value) }
	if o.goProxy != "" {
		arg("GOPROXY", goProxyList(o.goProxy))
	}
	if o.npmProxy != "" {
		arg("npm_config_registry", o.npmProxy)
		arg("BUN_INSTALL_REGISTRY", o.npmProxy)
		arg("YARN_NPM_REGISTRY_SERVER", o.npmProxy)
		if u, err := url.Parse(o.npmProxy); err == nil && u.Scheme == "http" {
			arg("YARN_UNSAFE_HTTP_WHITELIST", u.Hostname())
		}
	}
	if len(d.words) > 0 {
		_, _ = io.WriteString(stdout, strings.Join(d.words, " ")+"\n")
	}
}

// hasSecret reports whether a proxy's URL has a user or a password, or the job token anywhere in it.
func hasSecret(s string) bool {
	token := os.Getenv("CI_JOB_TOKEN")
	u, err := url.Parse(s)
	return err == nil && u.User != nil || token != "" && strings.Contains(s, token)
}

var errColon = errors.New("docker can not mount a path with a colon")

// containerPath is v, or def when docker would refuse v and so stop the job.
func containerPath(log *slog.Logger, name, v, def string) string {
	if strings.HasPrefix(v, "/") && !strings.Contains(v, ":") {
		return v
	}
	log.Warn("hook_container_path_ignored", "flag", name, "used", def)
	return def
}

// dockerSiloBinary finds the binary to mount. Docker makes a directory of a source that is not there, and Go stops
// the build when its GOCACHEPROG does not start, so one that can not work is an error.
func dockerSiloBinary(bin string) (string, error) {
	if bin == "" && hookGOOS != "linux" {
		return "", fmt.Errorf("this is a %s binary, a container needs a linux one: give it with --silo-bin", hookGOOS)
	}
	bin, err := findSilo(bin)
	if err == nil && strings.Contains(bin, ":") {
		err = errColon
	}
	return bin, err
}

func dockerGo(d *dockerArgs, log *slog.Logger, o hookOpts, inSilo, inGoCache string) {
	if own := os.Getenv("GOCACHEPROG"); own != "" && !strings.HasSuffix(own, " gocacheprog") {
		log.Info("hook_go_skipped", "already_set", "GOCACHEPROG")
		return
	}
	prog, err := goCacheProg(inSilo)
	if err != nil {
		log.Warn("hook_silo_binary_unusable", "error", err.Error())
		return
	}
	d.env("GOCACHEPROG", prog)
	if o.goCacheDir != "" {
		dir, err := filepath.Abs(o.goCacheDir)
		if err == nil && strings.Contains(dir, ":") {
			err = errColon
		}
		if err == nil {
			err = os.MkdirAll(dir, 0o755) // else docker makes it, for root
		}
		if err != nil {
			log.Warn("hook_go_cache_dir_skipped", "error", err.Error())
		} else {
			d.add("-v", dir+":"+inGoCache)
		}
	}
	d.env("SILO_GO_CACHE_DIR", inGoCache)
	if o.readOnly || envTrue("SILO_GO_CACHE_READONLY") {
		d.env("SILO_GO_CACHE_READONLY", "1")
	}
	if envTrue("SILO_GO_CACHE_STATS") {
		d.env("SILO_GO_CACHE_STATS", "1")
		d.add("-e", "CI_JOB_ID") // the request_id of the line it logs
	}
}

func dockerCargo(d *dockerArgs, log *slog.Logger, o hookOpts) {
	endpoint := o.base + "/sccache"
	if o.jobSet("SCCACHE_WEBDAV_ENDPOINT", endpoint) {
		log.Info("hook_sccache_skipped", "already_set", "SCCACHE_WEBDAV_ENDPOINT")
		return
	}
	if o.sccacheErr != nil {
		log.Warn("hook_sccache_skipped", "error", o.sccacheErr.Error())
		return
	}
	d.env("SCCACHE_WEBDAV_ENDPOINT", endpoint)
	d.env("SCCACHE_WEBDAV_USERNAME", "silo")
	d.secret("SCCACHE_WEBDAV_PASSWORD", o)
}

// findSilo returns the absolute path of the silo binary bin, or of this executable when bin is empty.
func findSilo(bin string) (string, error) {
	var err error
	if bin == "" {
		bin, err = os.Executable()
	} else {
		bin, err = exec.LookPath(bin)
	}
	if err != nil {
		return "", err
	}
	return filepath.Abs(bin)
}

// goCacheProg is the GOCACHEPROG value that runs bin. Go splits it at spaces and takes one kind of quotes, without
// escapes.
func goCacheProg(bin string) (string, error) {
	if strings.ContainsAny(bin, " \t\r\n'\"") {
		switch {
		case !strings.Contains(bin, "'"):
			bin = "'" + bin + "'"
		case !strings.Contains(bin, `"`):
			bin = `"` + bin + `"`
		default:
			return "", errors.New("its path has both kinds of quotes")
		}
	}
	return bin + " gocacheprog", nil
}

func hookGo(env *shellEnv, log *slog.Logger, bin, cacheDir string, readOnly bool) {
	if cacheDir != "" {
		if abs, err := filepath.Abs(cacheDir); err == nil {
			cacheDir = abs
		}
		env.set("SILO_GO_CACHE_DIR", cacheDir)
	}
	if readOnly {
		env.set("SILO_GO_CACHE_READONLY", "1")
	}
	if os.Getenv("GOCACHEPROG") != "" {
		return
	}
	// Go stops the build when it cannot start its GOCACHEPROG, so one that is not there is not exported.
	bin, err := findSilo(bin)
	prog := ""
	if err == nil {
		prog, err = goCacheProg(bin)
	}
	if err != nil {
		log.Warn("hook_silo_binary_unusable", "error", err.Error())
		return
	}
	env.set("GOCACHEPROG", prog)
}

func hookGradle(env *shellEnv, log *slog.Logger, ro string) {
	dir := prepareGradle(log, ro, hookGradleRO)
	if dir != "" && os.Getenv("GRADLE_RO_DEP_CACHE") == "" {
		env.set("GRADLE_RO_DEP_CACHE", dir)
	}
}

// prepareGradle writes the init script into the job's Gradle home, if it has one, and returns the first of the
// read-only caches that is there.
func prepareGradle(log *slog.Logger, ros ...string) string {
	if home := os.Getenv("GRADLE_USER_HOME"); home != "" {
		if _, _, err := gradlehome.WriteInit(home); err != nil {
			log.Warn("hook_gradle_init_failed", "error", err.Error())
		}
	}
	for _, d := range ros {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			return abs
		}
	}
	return ""
}

func hookCargo(env *shellEnv, log *slog.Logger, o hookOpts) {
	endpoint := o.base + "/sccache"
	if o.jobSet("SCCACHE_WEBDAV_ENDPOINT", endpoint) {
		return
	}
	// sccache does not start, and so fails the build, when it cannot reach its storage at the start.
	if o.sccacheErr != nil {
		log.Warn("hook_sccache_skipped", "error", o.sccacheErr.Error())
		return
	}
	env.set("SCCACHE_WEBDAV_ENDPOINT", endpoint)
	env.set("SCCACHE_WEBDAV_USERNAME", "silo")
	env.raw("SCCACHE_WEBDAV_PASSWORD", o.tokenExpr())
	if _, err := exec.LookPath("sccache"); err == nil && os.Getenv("RUSTC_WRAPPER") == "" {
		env.set("RUSTC_WRAPPER", "sccache")
	}
}

// hookProbe fails when the pool server does not answer or has no build cache. It asks for the one cache route
// that needs neither a token nor the disk.
func hookProbe(ctx context.Context, server string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v8/artifacts/status", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the pool server has no build cache: status %d", resp.StatusCode)
	}
	return nil
}

func hookTurbo(env *shellEnv, log *slog.Logger, server, tokenExpr string) {
	if turboSet(log) {
		return
	}
	env.set("TURBO_API", server)
	env.set("TURBO_TEAM", "silo")
	env.raw("TURBO_TOKEN", tokenExpr)
}

// turboSet reports whether the project has a remote cache of its own.
func turboSet(log *slog.Logger) bool {
	for _, n := range []string{"TURBO_API", "TURBO_TOKEN", "TURBO_TEAM", "TURBO_TEAMID"} {
		if os.Getenv(n) != "" {
			log.Info("hook_turbo_skipped", "already_set", n)
			return true
		}
	}
	return false
}

// hookPostBuild drops the database leases of this job. A host without the engine has no socket and nothing to do.
func hookPostBuild(args []string, stderr io.Writer, log *slog.Logger) {
	fs := flag.NewFlagSet("hook post-build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", "", "the silo db daemon's socket (default $SILO_DB_SOCKET, else "+hookDBSocket+")")
	if fs.Parse(args) != nil {
		return
	}
	job := os.Getenv("CI_JOB_ID")
	for _, p := range []string{os.Getenv("SILO_DB_SOCKET"), hookDBSocket} {
		if *sock == "" {
			*sock = p
		}
	}
	if job == "" {
		return
	}
	if _, err := os.Stat(*sock); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookReleaseTimeout)
	defer cancel()
	n, err := db.NewClient(*sock).Release(ctx, db.ReleaseWire{Holder: job})
	if err != nil {
		log.Warn("hook_db_release_failed", "error", err.Error())
		return
	}
	if n > 0 {
		log.Info("hook_db_released", "leases", n)
	}
}
