package db

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

// daemon runs a Server over a fake engine on a unix socket and returns a client for it. The socket lives in
// /tmp: a unix socket path is limited to ~104 bytes and t.TempDir() is longer on macOS.
func daemon(t *testing.T, f *fakeEngine, set func(*Settings)) (*Client, *Manager, *clock) {
	t.Helper()
	c := newClock()
	m := newMgr(f, c, set)
	dir, err := os.MkdirTemp("/tmp", "silodb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := Listen(filepath.Join(dir, "s.sock"), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&Server{M: m}).Serve(ctx, l, time.Hour)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return NewClient(filepath.Join(dir, "s.sock")), m, c
}

func leaseOpts(cl *Client, migrate string, out, errw io.Writer) LeaseOptions {
	files := []memo.FileID{{Path: "migrations/1.sql", ID: "g:1"}}
	return LeaseOptions{Migrations: "migrations", Migrate: migrate, Client: cl, Host: "127.0.0.1", Stdout: out, Stderr: errw,
		Getenv: func(k string) string { return map[string]string{"CI_PROJECT_PATH": "grp/proj", "CI_JOB_ID": "77"}[k] },
		Files:  func(context.Context, string, string, []string) ([]memo.FileID, error) { return files, nil },
		RunMigrate: func(_ context.Context, cmd string, env []string, _ io.Writer) error {
			if strings.Contains(cmd, "fail") {
				return errors.New("exit status 1")
			}
			joined := strings.Join(env, "\n")
			if !strings.Contains(joined, "DATABASE_URL=postgres://postgres:") || !strings.Contains(joined, "/bld_") {
				return errors.New("the migrate command must see DATABASE_URL of the scratch database: " + joined)
			}
			return nil
		}}
}

func TestRunLeaseBuildThenHitAndRelease(t *testing.T) {
	f := newFake()
	cl, _, _ := daemon(t, f, nil)
	var out, errw bytes.Buffer
	if err := RunLease(context.Background(), leaseOpts(cl, "goose up", &out, &errw)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errw.String(), "migrations ran once") || f.creates != 1 {
		t.Fatalf("first lease must build: %s", errw.String())
	}
	if !strings.Contains(out.String(), "export DATABASE_URL='postgres://postgres:") || !strings.Contains(out.String(), "export SILO_DB_LEASE='lease_") {
		t.Fatalf("stdout must be eval-able exports: %s", out.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !strings.HasPrefix(line, "export ") {
			t.Fatalf("stdout line is not an export (the caller evals it): %q", line)
		}
	}
	first := out.String()
	out.Reset()
	errw.Reset()
	if err := RunLease(context.Background(), leaseOpts(cl, "goose up", &out, &errw)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errw.String(), "lease from template in") || f.creates != 1 {
		t.Fatalf("second lease must be a copy: %s (creates %d)", errw.String(), f.creates)
	}
	if out.String() == first {
		t.Fatal("two live leases got the same database")
	}
	if err := RunRelease(context.Background(), cl, "", func(k string) string { return map[string]string{"CI_JOB_ID": "77"}[k] }, io.Discard); err != nil {
		t.Fatal(err)
	}
	for n := range f.names() {
		if strings.HasPrefix(n, "lease_") {
			t.Fatalf("release by job id left %s", n)
		}
	}
}

func TestRunLeaseFailedMigrateLeavesNoTemplate(t *testing.T) {
	f := newFake()
	cl, _, _ := daemon(t, f, nil)
	var out bytes.Buffer
	err := RunLease(context.Background(), leaseOpts(cl, "fail", &out, io.Discard))
	if err == nil || !strings.Contains(err.Error(), "no template was kept") {
		t.Fatalf("want the migrate failure, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("a failed lease printed exports: %s", out.String())
	}
	if len(f.names()) != 0 {
		t.Fatalf("a failed migrate left databases behind: %v", f.names())
	}
}

func TestRunLeasePerPackage(t *testing.T) {
	f := newFake()
	cl, _, _ := daemon(t, f, nil)
	var out bytes.Buffer
	o := leaseOpts(cl, "goose up", &out, io.Discard)
	o.PerPackage = 3
	if err := RunLease(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"DATABASE_URL_1", "DATABASE_URL_2", "DATABASE_URL_3", "TEST_POSTGRES_DSN_3"} {
		if !strings.Contains(out.String(), "export "+k+"=") {
			t.Fatalf("missing %s in %s", k, out.String())
		}
	}
}

func TestRunLeaseLimitIsAnError(t *testing.T) {
	f := newFake()
	cl, _, _ := daemon(t, f, func(s *Settings) { s.MaxLeases = 1 })
	if err := RunLease(context.Background(), leaseOpts(cl, "goose up", io.Discard, io.Discard)); err != nil {
		t.Fatal(err)
	}
	err := RunLease(context.Background(), leaseOpts(cl, "goose up", io.Discard, io.Discard))
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "lease_limit" {
		t.Fatalf("want lease_limit, got %v", err)
	}
}

func TestRunLeaseNeedsFlags(t *testing.T) {
	if err := RunLease(context.Background(), LeaseOptions{Migrations: "m"}); err == nil {
		t.Fatal("no --migrate must be an error")
	}
	if err := RunLease(context.Background(), LeaseOptions{Engine: "mysql", Migrations: "m", Migrate: "x"}); err == nil {
		t.Fatal("only postgres is supported")
	}
}

func TestListenRefusesLiveSocketAndReplacesStale(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "silodb")
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "s.sock")
	l, err := Listen(p, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(p, ""); err == nil {
		t.Fatal("a second daemon must not take over a live socket")
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode %v, want 0660", st.Mode().Perm())
	}
	l.Close()
	l2, err := Listen(p, "") // the file of a dead daemon is replaced
	if err != nil {
		t.Fatal(err)
	}
	l2.Close()
}

func TestEngineHostAndGateway(t *testing.T) {
	route := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t010200C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"eth0\t000200C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	if gw := DefaultGateway(route); gw != "192.0.2.1" {
		t.Fatalf("gateway %q", gw)
	}
	if h := EngineHost(false, route); h != "127.0.0.1" {
		t.Fatalf("on the host: %q", h)
	}
	if h := EngineHost(true, route); h != "192.0.2.1" {
		t.Fatalf("in a container: %q", h)
	}
	if h := EngineHost(true, ""); h != "127.0.0.1" {
		t.Fatalf("no route: %q", h)
	}
}

func TestDSN(t *testing.T) {
	if got := DSN("10.0.0.1", 54329, "p@ss/word", "lease_x_0"); got != "postgres://postgres:p%40ss%2Fword@10.0.0.1:54329/lease_x_0?sslmode=disable" {
		t.Fatal(got)
	}
	if got := DSN("::1", 5, "p", "d"); got != "postgres://postgres:p@[::1]:5/d?sslmode=disable" {
		t.Fatal(got)
	}
}

func TestGatherFilesKeyFollowsMigrations(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	os.MkdirAll(filepath.Join(dir, "migrations"), 0o755)
	os.WriteFile(filepath.Join(dir, "migrations", "1.sql"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "seed.sql"), []byte("s"), 0o644)
	run("init", "-q")
	run("add", ".")
	run("commit", "-qm", "init")
	key := func(extra ...string) string {
		files, err := GatherFiles(context.Background(), dir, "migrations", extra)
		if err != nil {
			t.Fatal(err)
		}
		return Key(KeyInputs{Engine: "postgres", ImageID: "i", Migrate: "up", Files: files})
	}
	clean := key()
	if clean != key() {
		t.Fatal("the key of a clean tree is not stable")
	}
	os.WriteFile(filepath.Join(dir, "other.txt"), []byte("changed"), 0o644)
	if key() != clean {
		t.Fatal("a file outside --migrations changed the key")
	}
	os.WriteFile(filepath.Join(dir, "migrations", "1.sql"), []byte("edited"), 0o644)
	dirty := key()
	if dirty == clean {
		t.Fatal("an uncommitted edit of a migration did not change the key")
	}
	os.WriteFile(filepath.Join(dir, "migrations", "2.sql"), []byte("new"), 0o644)
	if key() == dirty {
		t.Fatal("an untracked new migration did not change the key")
	}
	withSeed := key("seed.sql")
	os.WriteFile(filepath.Join(dir, "seed.sql"), []byte("s2"), 0o644)
	if key("seed.sql") == withSeed {
		t.Fatal("a --key-files file did not change the key")
	}
	if _, err := GatherFiles(context.Background(), dir, "nothing-here", nil); err == nil {
		t.Fatal("a --migrations directory with no files must be an error, not a key that ignores the migrations")
	}
	if _, err := GatherFiles(context.Background(), dir, "../outside", nil); err == nil {
		t.Fatal("a path outside the repository must be an error")
	}
}

func TestFileSinkEventsAndStatus(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	s := &FileSink{Dir: dir, Now: c.Now}
	s.Event(Event{Time: c.Now().Add(-8 * 24 * time.Hour), Kind: "hit", Project: "old"}) // outside the window
	s.Event(Event{Time: c.Now(), Kind: "hit", Project: "a", MS: 40})
	s.Event(Event{Time: c.Now(), Kind: "build", Project: "a", MS: 9000})
	f := newFake()
	m := newMgr(f, c, nil)
	m.Sink = s
	st := m.Status(context.Background(), nil)
	s.Status(st)
	if st.Hits != 1 || st.Builds != 1 || len(st.Projects) != 1 || st.Projects[0].Project != "a" {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "db-status.json")); err != nil {
		t.Fatal("status file not written")
	}
}
