package memo

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// doClaim is e.do with the project claim header of a lookup.
func (e *env) doClaim(t *testing.T, key, token, claim string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/memo/"+key, nil)
	req.Header.Set("JOB-TOKEN", token)
	if claim != "" {
		req.Header.Set(ClaimHeader, claim)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// slowGitLab makes every GitLab answer take d.
func slowGitLab(e *env, d time.Duration) {
	inner := e.gl.Config.Handler
	e.gl.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(d); inner.ServeHTTP(w, r) })
}

func TestLookupDoesNotWaitForGitLab(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"seed": jobA, "tA": jobA})
	if code, body := e.do(t, "POST", k1, "seed", rec()); code != 201 {
		t.Fatalf("seed: %d %s", code, body)
	}
	slowGitLab(e, 700*time.Millisecond)
	start := time.Now()
	code, body := e.doClaim(t, k1, "tA", "10") // tA is not verified yet
	took := time.Since(start)
	if code != 200 || !strings.Contains(body, `"ci-1"`) {
		t.Fatalf("lookup: %d %s", code, body)
	}
	if took > 300*time.Millisecond {
		t.Errorf("the lookup took %v: it waited for GitLab", took)
	}
	e.svc.V.Wait() // the background verification finishes and fills the cache
	if _, ok := e.svc.V.Cached("tA"); !ok {
		t.Error("the token was not verified in the background")
	}
	// the record that follows finds the token cached: fast.
	start = time.Now()
	if code, _ := e.do(t, "POST", k2, "tA", rec()); code != 201 {
		t.Fatalf("record after a lookup: %d", code)
	}
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Errorf("the record took %v: the token should have been cached by the lookup", took)
	}
	// counted once the claim was verified
	var hits int
	for _, st := range e.svc.Store.AllStats() {
		if st.Project == "p10" {
			hits = st.Hits
		}
	}
	if hits != 1 {
		t.Errorf("hits counted for p10 = %d, want 1", hits)
	}
}

func TestLookupWithoutClaimStillVerifiesFirst(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	e.do(t, "POST", k1, "tA", rec())
	slowGitLab(e, 300*time.Millisecond)
	e.gl.jobs["tNew"] = jobA
	start := time.Now()
	code, _ := e.doClaim(t, k1, "tNew", "") // an old client: no claim
	if code != 200 || time.Since(start) < 300*time.Millisecond {
		t.Errorf("no claim: code %d after %v; an unclaimed read must wait for GitLab", code, time.Since(start))
	}
	if code, _ := e.doClaim(t, k1, "nonsense", ""); code != 404 {
		t.Errorf("no claim, bad token: %d", code)
	}
}

// A mismatched claim: refused for writes, a miss once the token is verified, and never counted or stored
// under the claimed project.
func TestMismatchedClaimIsRefused(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tB": jobB})
	e.do(t, "POST", k1, "tA", rec())
	before := len(e.svc.Store.AllStats())
	// B's token claims project 10 (A's): the record is returned unverified, but B is found out in the
	// background and nothing is counted for A.
	code, _ := e.doClaim(t, k1, "tB", "10")
	e.svc.V.Wait()
	statsA := func() Stats {
		for _, st := range e.svc.Store.AllStats() {
			if st.Project == "p10" {
				return st
			}
		}
		return Stats{}
	}
	if code != 200 {
		t.Fatalf("unverified read of the claimed project: %d", code)
	}
	if st := statsA(); st.Hits != 0 || st.Misses != 0 {
		t.Errorf("a lookup from another project was counted for A: %+v", st)
	}
	// from now on tB is verified as project 20: the same claim is a miss.
	if code, _ := e.doClaim(t, k1, "tB", "10"); code != 404 {
		t.Errorf("verified token, other project's claim: %d, want a miss", code)
	}
	// B's own record under the same key must not answer a claim for project 10 either.
	rb := rec()
	rb["project"], rb["project_id"] = "grp/other", 20
	if code, _ := e.do(t, "POST", k1, "tB", rb); code != 201 {
		t.Fatalf("B's own record: %d", code)
	}
	if code, _ := e.doClaim(t, k1, "tB", "10"); code != 404 {
		t.Errorf("a verified token answered a claim for another project: %d, want a miss", code)
	}
	// and its record with the claimed id is refused (403).
	if code, _ := e.do(t, "POST", k2, "tB", rec()); code != 403 {
		t.Errorf("record naming project 10 with project 20's token: %d, want 403", code)
	}
	if _, ok := e.svc.Store.Peek("p10", k2); ok {
		t.Error("the refused record was stored")
	}
	_ = before
}

func TestFalseClaimLeavesNothingBehind(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	if code, _ := e.doClaim(t, k1, "garbage", "424242"); code != 404 {
		t.Fatalf("garbage token: %d", code)
	}
	e.svc.V.Wait()
	entries, _ := os.ReadDir(e.svc.Store.Dir)
	if len(entries) != 0 {
		t.Errorf("an unverified lookup made %d entries in the store", len(entries))
	}
	if _, ok := e.svc.V.Cached("garbage"); ok {
		t.Error("a refused token was cached")
	}
}

func TestVerifierSharesOneGitLabCallPerToken(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	slowGitLab(e, 150*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := e.svc.V.Verify(context.Background(), "tA"); err != nil || p.ID != 10 {
				t.Errorf("verify: %+v %v", p, err)
			}
		}()
	}
	wg.Wait()
	if n := e.gl.calls.Load(); n != 2 { // /job and /projects/10, once
		t.Errorf("GitLab called %d times for 10 concurrent verifications, want 2", n)
	}
}

func TestClientSendsItsProjectClaim(t *testing.T) {
	var got atomicString
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			got.Set(r.Header.Get(ClaimHeader) + "|" + r.Header.Get("JOB-TOKEN"))
		}
		http.Error(w, "miss", 404)
	}))
	defer srv.Close()
	s := newStep(t, newEnv(t, nil))
	s.run(func(o *Options) { o.Server = srv.URL })
	if got.Get() != "10|tA" {
		t.Errorf("headers = %q", got.Get())
	}
}

type atomicString struct {
	mu sync.Mutex
	s  string
}

func (a *atomicString) Set(s string) { a.mu.Lock(); a.s = s; a.mu.Unlock() }
func (a *atomicString) Get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.s }

// A hit against a server whose GitLab sleeps 700 ms does not include those 700 ms (the whole client path).
func TestClientHitDoesNotIncludeGitLabLatency(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s := newStep(t, e)
	s.run() // seeds the record, verified token cached
	e.svc.V.Wait()
	// a new job of the same project: a token the server has not seen
	e.gl.mu.Lock()
	e.gl.jobs["tNew"] = jobA
	e.gl.mu.Unlock()
	slowGitLab(e, 700*time.Millisecond)
	s.vars["CI_JOB_TOKEN"] = "tNew"
	start := time.Now()
	_, out := s.run()
	took := time.Since(start)
	if !strings.Contains(out, "skipped") {
		t.Fatalf("want a hit, got %q (stderr %q)", out, s.err.String())
	}
	if took > 300*time.Millisecond {
		t.Errorf("a hit took %v with GitLab at 700 ms", took)
	}
	e.svc.V.Wait()
}

func TestCITop(t *testing.T) {
	repoDir := repo(t, map[string]string{"a.go": "x", "sub/b.go": "y"})
	if top, prefix, ok := CITop(repoDir, repoDir); !ok || prefix != "" || top == "" {
		t.Errorf("at the top: %q %q %v", top, prefix, ok)
	}
	if _, prefix, ok := CITop(filepath.Join(repoDir, "sub"), repoDir); !ok || prefix != "sub/" {
		t.Errorf("in a subdirectory: %q %v", prefix, ok)
	}
	if _, _, ok := CITop(repoDir, ""); ok {
		t.Error("no CI_PROJECT_DIR must not be trusted")
	}
	other := repo(t, map[string]string{"z.go": "z"})
	if _, _, ok := CITop(other, repoDir); ok {
		t.Error("a working directory outside CI_PROJECT_DIR must fall back to git")
	}
	runGit(t, repoDir, "init", "-q", "sub") // a nested repository between cwd and the top
	if _, _, ok := CITop(filepath.Join(repoDir, "sub"), repoDir); ok {
		t.Error("a nested repository must fall back to git")
	}
	if _, _, ok := CITop(repoDir, t.TempDir()); ok {
		t.Error("a CI_PROJECT_DIR that is not a repository must fall back to git")
	}
}

func TestKeyFromCIProjectDirEqualsKeyFromGit(t *testing.T) {
	dir := repo(t, map[string]string{"a.go": "package a", "b/b.go": "package b"})
	write(t, dir, "a.go", "package a // dirty")
	write(t, dir, "new.go", "untracked")
	mk := func(vars map[string]string) string {
		o := Options{Dir: dir, Name: "n", Argv: []string{"x"}, Getenv: func(k string) string { return vars[k] }}
		o.defaults()
		k, _, why := o.key(context.Background())
		if k == "" {
			t.Fatal(why)
		}
		return k
	}
	if mk(nil) != mk(map[string]string{"CI_PROJECT_DIR": dir}) {
		t.Error("the key must not depend on how the top was found")
	}
}

func TestLookupRefusesWhenGitLabUnconfiguredOrTokenRefused(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	if code, _ := e.do(t, "POST", k1, "tA", rec()); code != 201 {
		t.Fatalf("seed: %d", code)
	}
	// Trigger a refusal for a bad token, wait for background verification to record it.
	_, _ = e.doClaim(t, k1, "bad-tok", "10")
	e.svc.V.Wait()
	if !e.svc.V.IsRefused("bad-tok") {
		t.Fatal("bad-tok should be remembered as refused")
	}
	// A second lookup with the refused token must miss immediately, never returning the record.
	if code, _ := e.doClaim(t, k1, "bad-tok", "10"); code != 404 {
		t.Fatalf("refused token with claim returned %d, want 404", code)
	}
	// When gitlab_url is unconfigured, reads must miss even with a project claim header.
	e.svc.V.URL = func() string { return "" }
	if code, _ := e.doClaim(t, k1, "any-tok", "10"); code != 404 {
		t.Fatalf("unconfigured gitlab_url with claim returned %d, want 404", code)
	}
}
