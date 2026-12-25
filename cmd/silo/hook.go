package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/db"
	"github.com/your-moon/silo/internal/gradlehome"
)

const (
	hookProbeTimeout   = 2 * time.Second
	hookReleaseTimeout = 15 * time.Second
)

// Where a host keeps these unless told otherwise; variables for the tests.
var (
	hookGradleRO = "/var/lib/silo/gradle-ro/current"
	hookDBSocket = "/run/silo/db.sock"
)

// cmdHook is `silo hook env|post-build`, which a runner calls around every job of every project. It returns no
// error, whatever happens: a job must not fail because of its cache.
func cmdHook(args []string, stdout, stderr io.Writer) {
	log := hookLogger(stderr)
	if len(args) == 0 {
		log.Error("hook_usage", "want", "silo hook env|post-build")
		return
	}
	switch args[0] {
	case "env":
		hookEnv(args[1:], stdout, stderr, log)
	case "post-build":
		hookPostBuild(args[1:], stderr, log)
	default:
		log.Error("hook_unknown_command", "command", args[0], "want", "silo hook env|post-build")
	}
}

// hookLogger writes one JSON object per line: constant message, values in fields, never a token.
func hookLogger(w io.Writer) *slog.Logger {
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
	return slog.New(h).With("service", "silo", "env", or("SILO_ENV", "unknown"), "logger", "hook", "request_id", or("CI_JOB_ID", "none"))
}

// shellEnv collects `export` lines. They are printed together at the end, so a job never evals half of them.
type shellEnv struct{ lines []string }

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (e *shellEnv) set(name, value string) { e.raw(name, shellQuote(value)) }
func (e *shellEnv) raw(name, expr string)  { e.lines = append(e.lines, "export "+name+"="+expr) }

func hookEnv(args []string, stdout, stderr io.Writer, log *slog.Logger) {
	defDir := os.Getenv("CI_PROJECT_DIR")
	if defDir == "" {
		defDir = "."
	}
	fs := flag.NewFlagSet("hook env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", defDir, "the job's work tree, whose files say which tools it uses (default $CI_PROJECT_DIR)")
	server := fs.String("server", os.Getenv("SILO_URL"), "pool server URL (default $SILO_URL; empty: print nothing)")
	// The default is not given to the flag package: it would print the token in the usage.
	tokenFlag := fs.String("token", "", "job token (default $CI_JOB_TOKEN; empty: print nothing)")
	siloBin := fs.String("silo-bin", "", "silo binary the job runs as its GOCACHEPROG (default this executable)")
	gradleRO := fs.String("gradle-ro-cache", "", "read-only Gradle dependency cache (default "+hookGradleRO+" if present)")
	goCacheDir := fs.String("go-cache-dir", "", "local Go cache directory of silo gocacheprog (sets SILO_GO_CACHE_DIR)")
	readOnly := fs.Bool("read-only", false, "read the Go cache without uploading to it (sets SILO_GO_CACHE_READONLY=1)")
	if fs.Parse(args) != nil {
		return // the flag package has said what is wrong
	}
	ciToken := os.Getenv("CI_JOB_TOKEN")
	token := ciToken
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			token = *tokenFlag
		}
	})
	base := strings.TrimRight(strings.TrimSpace(*server), "/")
	if base == "" || token == "" {
		return
	}
	if u, err := url.Parse(base); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		log.Warn("hook_bad_server_url")
		return
	}
	tokenExpr := shellQuote(token)
	if token == ciToken {
		tokenExpr = `"${CI_JOB_TOKEN}"` // the job's shell has it: the value itself is never printed
	}
	has := func(names ...string) bool {
		for _, n := range names {
			if fi, err := os.Stat(filepath.Join(*dir, n)); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}
		return false
	}
	isGo := has("go.mod")
	isGradle := has("build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts")

	var env shellEnv
	if isGo || isGradle {
		// silo gocacheprog and the Gradle init script read these two themselves.
		if os.Getenv("SILO_URL") != base {
			env.set("SILO_URL", base)
		}
		if token != ciToken {
			log.Warn("hook_token_not_used", "reason", "Go and Gradle read CI_JOB_TOKEN, which is not the --token given")
		}
	}
	if isGo {
		hookGo(&env, log, *siloBin, *goCacheDir, *readOnly)
	}
	if isGradle {
		hookGradle(&env, log, *gradleRO)
	}
	if has("Cargo.toml") {
		hookCargo(&env, log, base, tokenExpr)
	}
	if has("turbo.json", "turbo.jsonc") {
		hookTurbo(&env, log, base, tokenExpr)
	}
	if len(env.lines) > 0 {
		_, _ = io.WriteString(stdout, strings.Join(env.lines, "\n")+"\n")
	}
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
	var err error
	if bin == "" {
		bin, err = os.Executable()
	} else {
		bin, err = exec.LookPath(bin)
	}
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		log.Warn("hook_silo_binary_unusable", "error", err.Error())
		return
	}
	prog := bin
	if strings.ContainsAny(bin, " \t\r\n'\"") { // Go splits the value at spaces and takes one kind of quotes, without escapes
		switch {
		case !strings.Contains(bin, "'"):
			prog = "'" + bin + "'"
		case !strings.Contains(bin, `"`):
			prog = `"` + bin + `"`
		default:
			log.Warn("hook_silo_binary_unusable", "error", "its path has both kinds of quotes")
			return
		}
	}
	env.set("GOCACHEPROG", prog+" gocacheprog")
}

func hookGradle(env *shellEnv, log *slog.Logger, ro string) {
	if home := os.Getenv("GRADLE_USER_HOME"); home != "" {
		if _, _, err := gradlehome.WriteInit(home); err != nil {
			log.Warn("hook_gradle_init_failed", "error", err.Error())
		}
	}
	if os.Getenv("GRADLE_RO_DEP_CACHE") != "" {
		return
	}
	for _, d := range []string{ro, hookGradleRO} {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			env.set("GRADLE_RO_DEP_CACHE", abs)
			return
		}
	}
}

func hookCargo(env *shellEnv, log *slog.Logger, server, tokenExpr string) {
	if os.Getenv("SCCACHE_WEBDAV_ENDPOINT") != "" {
		return
	}
	// sccache does not start, and so fails the build, when it cannot reach its storage at the start.
	if err := hookProbe(server); err != nil {
		log.Warn("hook_sccache_skipped", "error", err.Error())
		return
	}
	env.set("SCCACHE_WEBDAV_ENDPOINT", server+"/sccache")
	env.set("SCCACHE_WEBDAV_USERNAME", "silo")
	env.raw("SCCACHE_WEBDAV_PASSWORD", tokenExpr)
	if _, err := exec.LookPath("sccache"); err == nil && os.Getenv("RUSTC_WRAPPER") == "" {
		env.set("RUSTC_WRAPPER", "sccache")
	}
}

// hookProbe fails when the pool server does not answer or has no build cache. It asks for the one cache route
// that needs neither a token nor the disk.
func hookProbe(server string) error {
	resp, err := (&http.Client{Timeout: hookProbeTimeout}).Get(server + "/v8/artifacts/status")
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
	for _, n := range []string{"TURBO_API", "TURBO_TOKEN", "TURBO_TEAM", "TURBO_TEAMID"} {
		if os.Getenv(n) != "" {
			log.Info("hook_turbo_skipped", "already_set", n) // the project has a remote cache of its own
			return
		}
	}
	env.set("TURBO_API", server)
	env.set("TURBO_TEAM", "silo")
	env.raw("TURBO_TOKEN", tokenExpr)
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
