package memo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// step is one CI job: a repository, an env, a counted command.
type step struct {
	t    *testing.T
	e    *env
	dir  string
	vars map[string]string
	runs atomic.Int64
	exit int
	out  *bytes.Buffer
	err  *bytes.Buffer
	img  map[string]string
}

func newStep(t *testing.T, e *env) *step {
	return &step{t: t, e: e, dir: repo(t, map[string]string{"a.go": "package a", "go.mod": "module m"}),
		vars: map[string]string{"CI_JOB_TOKEN": "tA", "CI_JOB_NAME": "unit", "CI_PROJECT_PATH": "grp/app", "CI_PROJECT_ID": "10", "CI_JOB_ID": "77", "CI_RUNNER_DESCRIPTION": "ci-1"},
		out:  &bytes.Buffer{}, err: &bytes.Buffer{}, img: map[string]string{"golang:1.25": "sha256:111"}}
}

func (s *step) run(mods ...func(*Options)) (int, string) {
	s.out.Reset()
	s.err.Reset()
	o := Options{
		Server: s.e.srv.URL, Argv: []string{"sh", "-c", "echo work"}, Dir: s.dir,
		Getenv:  func(k string) string { return s.vars[k] },
		LookupE: func(k string) (string, bool) { v, ok := s.vars[k]; return v, ok },
		ImageID: func(r string) (string, error) {
			if id, ok := s.img[r]; ok {
				return id, nil
			}
			return "", errors.New("no such image")
		},
		Stdout: s.out, Stderr: s.err, Stdin: strings.NewReader(""),
		Exec: func(_ context.Context, argv []string, _ io.Reader, out, _ io.Writer) int {
			s.runs.Add(1)
			io.WriteString(out, "work\n")
			return s.exit
		},
	}
	for _, m := range mods {
		m(&o)
	}
	return Run(context.Background(), o), s.out.String()
}

func (s *step) wantRan(n int64, what string) {
	s.t.Helper()
	if got := s.runs.Load(); got != n {
		s.t.Fatalf("%s: command ran %d times in total, want %d (stderr %q)", what, got, n, s.err.String())
	}
}

func TestRunSkipsOnTheSameInputs(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	if code, out := s.run(); code != 0 || out != "work\n" {
		t.Fatalf("first run: %d %q", code, out)
	}
	s.wantRan(1, "first run")
	e.now = e.now.Add(time.Minute)
	code, out := s.run()
	s.wantRan(1, "second run, same inputs")
	if code != 0 {
		t.Fatalf("hit exit code %d", code)
	}
	want := "silo memo: unit passed for these exact inputs on ci-1 at 2026-12-06 12:00 UTC (job 77, 0s); skipped\n"
	if out != want {
		t.Errorf("hit message\n got %q\nwant %q", out, want)
	}
}

func TestRunRunsAgainWhenAnyInputChanges(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tB": jobB})
	s := newStep(t, e)
	withEnv := func(o *Options) { o.Env = []string{"GOFLAGS"} }
	withImg := func(o *Options) { o.Images = []string{"golang:1.25"} }
	s.run(withEnv, withImg)
	s.wantRan(1, "seed")
	s.run(withEnv, withImg)
	s.wantRan(1, "unchanged")

	steps := []struct {
		name  string
		apply func()
		mod   []func(*Options)
	}{
		{"env set but empty (was unset)", func() { s.vars["GOFLAGS"] = "" }, []func(*Options){withEnv, withImg}},
		{"env value", func() { s.vars["GOFLAGS"] = "-race" }, []func(*Options){withEnv, withImg}},
		{"image digest", func() { s.img["golang:1.25"] = "sha256:222" }, []func(*Options){withEnv, withImg}},
		{"file content (dirty)", func() { write(t, s.dir, "a.go", "package a // x") }, []func(*Options){withEnv, withImg}},
		{"untracked file", func() { write(t, s.dir, "new.go", "package a") }, []func(*Options){withEnv, withImg}},
		{"command", func() {}, []func(*Options){withEnv, withImg, func(o *Options) { o.Argv = []string{"sh", "-c", "echo other"} }}},
		{"name", func() { s.vars["CI_JOB_NAME"] = "lint" }, []func(*Options){withEnv, withImg}},
		{"project", func() {
			s.vars["CI_PROJECT_PATH"], s.vars["CI_PROJECT_ID"], s.vars["CI_JOB_TOKEN"] = "grp/other", "20", "tB"
		}, []func(*Options){withEnv, withImg}},
		{"key-files set", func() {}, []func(*Options){withEnv, withImg, func(o *Options) { o.Globs = []string{"*.go"} }}},
	}
	n := int64(1)
	for _, st := range steps {
		st.apply()
		s.run(st.mod...)
		n++
		s.wantRan(n, "after changing "+st.name)
		s.run(st.mod...)
		s.wantRan(n, "second run after changing "+st.name+" (it must now hit)")
	}
}

func TestRunNeverRecordsAFailure(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.exit = 3
	if code, _ := s.run(); code != 3 {
		t.Fatalf("exit code %d, want the command's 3", code)
	}
	if code, _ := s.run(); code != 3 {
		t.Fatalf("second exit code %d", code)
	}
	s.wantRan(2, "a failure is never skipped")
	if n := count(t, e.svc.Store, "p10"); n != 0 {
		t.Errorf("%d records after only failures", n)
	}
}

func TestRunFailsOpenToRunning(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.run() // a record exists
	s.wantRan(1, "seed")

	cases := map[string]func(*Options){
		"server down":    func(o *Options) { o.Server = "http://127.0.0.1:1" },
		"no server":      func(o *Options) { o.Server = "" },
		"server garbage": func(o *Options) { o.Server = httptestGarbage(t) },
	}
	n := int64(1)
	for name, m := range cases {
		code, out := s.run(m)
		n++
		if code != 0 || out != "work\n" {
			t.Errorf("%s: %d %q", name, code, out)
		}
		s.wantRan(n, name)
	}
	s.vars["CI_JOB_TOKEN"] = ""
	s.run()
	n++
	s.wantRan(n, "no job token")
	// A lookup is answered before GitLab has verified the token (see Service.get), so a token GitLab refuses
	// still skips a step that its claimed project already passed; it can never record one.
	s.vars["CI_JOB_TOKEN"] = "bad"
	if _, out := s.run(); !strings.Contains(out, "skipped") {
		t.Errorf("unverified lookup of the claimed project's own record: %q", out)
	}
	s.wantRan(n, "token GitLab refuses, record exists")
	s.vars["CI_JOB_NAME"] = "other-step" // no record for this key: it runs, and its pass is refused
	s.run()
	n++
	s.wantRan(n, "token GitLab refuses, no record")
	if !strings.Contains(s.err.String(), "not recorded") {
		t.Errorf("a refused token recorded a pass: %q", s.err.String())
	}
	s.vars["CI_JOB_NAME"] = "unit"
	s.vars["CI_JOB_TOKEN"] = "tA"

	e.gl.Close() // GitLab down: a new token cannot be verified; the read still works, a write is refused
	e.gl.mu.Lock()
	e.gl.jobs["fresh"] = jobA
	e.gl.mu.Unlock()
	s.vars["CI_JOB_TOKEN"] = "fresh"
	s.run()
	s.wantRan(n, "GitLab down, record exists")
	s.vars["CI_JOB_NAME"] = "other-step-2"
	s.run()
	n++
	s.wantRan(n, "GitLab down, no record")
}

func httptestGarbage(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, "<html>not json</html>")
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRunFailsOpenOnATimeout(t *testing.T) {
	old := lookupTimeout
	lookupTimeout = 150 * time.Millisecond
	defer func() { lookupTimeout = old }()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.run()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			time.Sleep(2 * time.Second)
		}
		http.Error(w, "late", 500)
	}))
	defer slow.Close()
	start := time.Now()
	code, _ := s.run(func(o *Options) { o.Server = slow.URL })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	s.wantRan(2, "slow server")
	if d := time.Since(start); d > time.Second {
		t.Errorf("a slow server held the job for %v", d)
	}
}

func TestRunNoKeyMeansRunning(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.run(func(o *Options) { o.Images = []string{"golang:1.25"} })
	s.wantRan(1, "seed")
	// The digest cannot be read: no guess, the command runs and nothing is recorded.
	s.run(func(o *Options) { o.Images = []string{"unknown:1"} })
	s.run(func(o *Options) { o.Images = []string{"unknown:1"} })
	s.wantRan(3, "unreadable image digest")
	if !strings.Contains(s.err.String(), "no key") {
		t.Errorf("stderr should say why: %q", s.err.String())
	}
	// Outside a repository there is no tree to key.
	s.run(func(o *Options) { o.Dir = t.TempDir() })
	s.run(func(o *Options) { o.Dir = t.TempDir() })
	s.wantRan(5, "not a repository: every run runs, none is recorded")
}

func TestRunSwitches(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.run()
	s.wantRan(1, "seed")

	s.vars["SILO_MEMO"] = "off"
	s.run()
	s.wantRan(2, "SILO_MEMO=off runs even on a hit")
	e.svc.V.Wait() // wait for the seed lookup's background check before changing the store clock
	e.svc.Store.Now = func() time.Time { return e.now.Add(time.Hour) }
	delete(s.vars, "SILO_MEMO")

	// off records nothing: a different step ran under off and is still a miss afterwards.
	s.vars["SILO_MEMO"] = "off"
	s.run(func(o *Options) { o.Argv = []string{"sh", "-c", "echo only-off"} })
	delete(s.vars, "SILO_MEMO")
	s.run(func(o *Options) { o.Argv = []string{"sh", "-c", "echo only-off"} })
	s.wantRan(4, "off must record nothing (the next run still has to run)")
	s.run(func(o *Options) { o.Argv = []string{"sh", "-c", "echo only-off"} })
	s.wantRan(4, "and that run recorded, so the next one hits")

	// refresh runs although a record exists, and records again.
	s.vars["SILO_MEMO"] = "refresh"
	s.run()
	s.wantRan(5, "SILO_MEMO=refresh runs on a hit")
	delete(s.vars, "SILO_MEMO")
	s.run()
	s.wantRan(5, "after refresh the record is there")
	recs := count(t, e.svc.Store, "p10")
	if recs != 2 {
		t.Errorf("%d records, want 2 (one per distinct step)", recs)
	}
}

func TestRunWithoutACommand(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	if code, _ := s.run(func(o *Options) { o.Argv = nil }); code != 2 {
		t.Errorf("no command: exit %d, want 2", code)
	}
}

func TestExecCmdPassesExitCodeAndStreams(t *testing.T) {
	var out, errb bytes.Buffer
	code := execCmd(context.Background(), []string{"sh", "-c", "cat; echo err >&2; exit 7"}, strings.NewReader("in\n"), &out, &errb)
	if code != 7 || out.String() != "in\n" || errb.String() != "err\n" {
		t.Errorf("code %d out %q err %q", code, out.String(), errb.String())
	}
	if code := execCmd(context.Background(), []string{"sh", "-c", "kill -TERM $$"}, nil, io.Discard, io.Discard); code != 128+15 {
		t.Errorf("killed by TERM: code %d", code)
	}
	if code := execCmd(context.Background(), []string{"/nonexistent/cmd"}, nil, io.Discard, io.Discard); code != 127 {
		t.Errorf("cannot start: code %d", code)
	}
}

// A server that answers anything but 200 is a miss even when the body looks like a record.
func TestRunNon200IsAMiss(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	liar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"name":"unit","host":"liar","job_id":1,"duration_s":5,"time":"2026-12-06T12:00:00Z"}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer liar.Close()
	for i := 1; i <= 2; i++ {
		s.run(func(o *Options) { o.Server = liar.URL })
		s.wantRan(int64(i), "500 with a record body")
	}
}
