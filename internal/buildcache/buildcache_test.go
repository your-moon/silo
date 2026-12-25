package buildcache

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

func TestStorePutOpenRoundTripAndNamespaces(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	key := strings.Repeat("ab", 16)
	if err := s.Put("p5", "gradle", key, strings.NewReader("hello"), 5); err != nil {
		t.Fatal(err)
	}
	f, n, err := s.Open("p5", "gradle", key)
	if err != nil || n != 5 {
		t.Fatalf("open: %v %d", err, n)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello" {
		t.Fatalf("body %q", b)
	}
	if _, _, err := s.Open("p6", "gradle", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another project must not see it: %v", err)
	}
	if _, _, err := s.Open("p5", "other", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another protocol must not see it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "p5", "gradle", key[:2], key)); err != nil {
		t.Fatalf("layout <ns>/<proto>/<key[:2]>/<key>: %v", err)
	}
	for _, bad := range []string{"", "a", "../etc/passwd", "a/b", ".hidden"} {
		if err := s.Put("p5", "gradle", bad, strings.NewReader("x"), 1); !errors.Is(err, ErrBadName) {
			t.Errorf("key %q accepted: %v", bad, err)
		}
	}
	if err := s.Put("../x", "gradle", key, strings.NewReader("x"), 1); !errors.Is(err, ErrBadName) {
		t.Errorf("bad namespace accepted: %v", err)
	}
}

func TestStoreHitTouchesMtime(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	key := strings.Repeat("cd", 16)
	s.Put("p1", "gradle", key, strings.NewReader("x"), 1)
	p := filepath.Join(s.Dir, "p1", "gradle", key[:2], key)
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(p, old, old)
	f, _, err := s.Open("p1", "gradle", key)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	fi, _ := os.Stat(p)
	if time.Since(fi.ModTime()) > time.Minute {
		t.Fatalf("a hit must touch the mtime (eviction goes by it), mtime is %v", fi.ModTime())
	}
	// Stat (HEAD) must not
	os.Chtimes(p, old, old)
	s.Stat("p1", "gradle", key)
	if fi, _ := os.Stat(p); time.Since(fi.ModTime()) < time.Hour {
		t.Fatal("Stat must not touch")
	}
}

func TestStoreSizeCapDeclaredAndStreamed(t *testing.T) {
	s := NewStore(t.TempDir(), 100)
	key := strings.Repeat("ef", 16)
	if err := s.Put("p1", "gradle", key, strings.NewReader("x"), 101); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("declared over the cap: %v", err)
	}
	if err := s.Put("p1", "gradle", key, bytes.NewReader(make([]byte, 5000)), -1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("streamed over the cap: %v", err)
	}
	if err := s.Put("p1", "gradle", key, bytes.NewReader(make([]byte, 100)), -1); err != nil {
		t.Fatalf("exactly the cap: %v", err)
	}
	if err := s.Put("p1", "gradle", strings.Repeat("12", 16), strings.NewReader("abc"), 10); err == nil {
		t.Fatal("a body shorter than its Content-Length must fail")
	}
	// nothing half-written is left behind or served
	var tmps, files int
	filepath.WalkDir(s.Dir, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			files++
			if strings.HasPrefix(d.Name(), ".tmp-") {
				tmps++
			}
		}
		return nil
	})
	if tmps != 0 || files != 1 {
		t.Fatalf("files %d tmp %d, want the one 100-byte entry", files, tmps)
	}
	st := s.Stats()
	if len(st) != 1 || st[0].Proto != "gradle" || st[0].Entries != 1 || st[0].Bytes != 100 || st[0].Puts != 1 || st[0].Rejected != 2 {
		t.Fatalf("stats %+v", st)
	}
}

func TestStoreCountsHitsAndMissesPerProtocol(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	k := strings.Repeat("aa", 8)
	s.Put("p1", "gradle", k, strings.NewReader("x"), 1)
	s.Put("p1", "bazel", k, strings.NewReader("x"), 1)
	for i := 0; i < 3; i++ {
		f, _, _ := s.Open("p1", "gradle", k)
		f.Close()
	}
	s.Open("p1", "gradle", "bb"+k)
	s.Miss("gradle")
	st := map[string]ProtoStats{}
	for _, p := range s.Stats() {
		st[p.Proto] = p
	}
	if g := st["gradle"]; g.Hits != 3 || g.Misses != 2 || g.HitRate() != 0.6 {
		t.Errorf("gradle %+v", g)
	}
	if b := st["bazel"]; b.Hits != 0 || b.Puts != 1 {
		t.Errorf("bazel %+v", b)
	}
}

// fakeGitLab verifies "tok5" as project 5 and "tok6" as project 6; every job is running.
func fakeGitLab(t *testing.T) *httptest.Server {
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := map[string]int{"tok5": 5, "tok6": 6}[r.Header.Get("JOB-TOKEN")]
		if id == 0 {
			http.Error(w, "no", 401)
			return
		}
		if r.URL.Path == "/api/v4/job" {
			json.NewEncoder(w).Encode(map[string]any{"status": "running", "pipeline": map[string]any{"project_id": id}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"path_with_namespace": "g/p"})
	}))
	t.Cleanup(gl.Close)
	return gl
}

func gradleServer(t *testing.T, glURL string, maxEntry int64) (*Service, *httptest.Server) {
	svc := NewService(t.TempDir(), maxEntry, memo.NewVerifier(func() string { return glURL }))
	mux := http.NewServeMux()
	svc.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return svc, ts
}

func req(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	r, _ := http.NewRequest(method, url, strings.NewReader(body))
	if token != "" {
		r.SetBasicAuth("gitlab-ci-token", token)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestGradleAdapter(t *testing.T) {
	gl := fakeGitLab(t)
	svc, ts := gradleServer(t, gl.URL, 64)
	u := ts.URL + "/gradle/cache/" + strings.Repeat("9f", 16)
	if c, _ := req(t, "GET", u, "tok5", ""); c != 404 {
		t.Fatalf("empty store: %d", c)
	}
	if c, _ := req(t, "PUT", u, "tok5", "outputs"); c != 201 {
		t.Fatalf("put: %d", c)
	}
	if c, b := req(t, "GET", u, "tok5", ""); c != 200 || b != "outputs" {
		t.Fatalf("get: %d %q", c, b)
	}
	if c, _ := req(t, "HEAD", u, "tok5", ""); c != 200 {
		t.Fatalf("head: %d", c)
	}
	if c, _ := req(t, "GET", u, "tok6", ""); c != 404 {
		t.Fatalf("another project's token must miss: %d", c)
	}
	if c, _ := req(t, "GET", u, "nope", ""); c != 404 {
		t.Fatalf("a bad token reads as a miss (fail open): %d", c)
	}
	if c, _ := req(t, "GET", u, "", ""); c != 404 {
		t.Fatalf("no credentials reads as a miss: %d", c)
	}
	if c, _ := req(t, "PUT", u, "nope", "x"); c != 401 {
		t.Fatalf("a bad token must not store: %d", c)
	}
	if c, _ := req(t, "PUT", ts.URL+"/gradle/cache/"+strings.Repeat("11", 16), "tok5", strings.Repeat("x", 65)); c != 413 {
		t.Fatalf("over the entry cap: %d", c)
	}
	if c, _ := req(t, "PUT", ts.URL+"/gradle/cache/x", "tok5", "x"); c != 400 {
		t.Fatalf("bad key: %d", c)
	}
	if _, err := os.Stat(filepath.Join(svc.Store.Dir, "p5", "gradle", "9f", strings.Repeat("9f", 16))); err != nil {
		t.Fatalf("stored under the verified project: %v", err)
	}
	gl.Close()
	// GitLab down: a read is a miss, a new token cannot be verified so a write is a 5xx, never a silent 2xx
	if c, _ := req(t, "GET", ts.URL+"/gradle/cache/"+strings.Repeat("22", 16), "tok-new", ""); c != 404 {
		t.Fatalf("gitlab down, read: %d", c)
	}
	if c, _ := req(t, "PUT", ts.URL+"/gradle/cache/"+strings.Repeat("22", 16), "tok-new", "x"); c != 503 {
		t.Fatalf("gitlab down, write: %d", c)
	}
}

func TestGradleStoreFailureIs5xx(t *testing.T) {
	gl := fakeGitLab(t)
	svc, ts := gradleServer(t, gl.URL, 64)
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o644)
	svc.Store.Dir = f // a store that cannot create directories
	if c, _ := req(t, "PUT", ts.URL+"/gradle/cache/"+strings.Repeat("33", 16), "tok5", "x"); c != 500 {
		t.Fatalf("store failure must surface as 5xx, got %d", c)
	}
	if c, _ := req(t, "GET", ts.URL+"/gradle/cache/"+strings.Repeat("33", 16), "tok5", ""); c != 404 {
		t.Fatalf("store failure on read is a miss: %d", c)
	}
}

func TestStoreLivePutDeltas(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	// First Stats() initializes s.use via synchronous walk (empty).
	if st := s.Stats(); len(st) != 0 {
		t.Fatalf("initial stats = %+v, want empty", st)
	}
	k1 := strings.Repeat("a1", 16)
	k2 := strings.Repeat("b2", 16)
	if err := s.Put("p1", "gradle", k1, strings.NewReader("12345"), 5); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("p1", "gradle", k2, strings.NewReader("1234567890"), 10); err != nil {
		t.Fatal(err)
	}
	// Overwrite k1 with a larger body: entries stays 2, bytes becomes 20.
	if err := s.Put("p1", "gradle", k1, strings.NewReader("0123456789"), 10); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if len(st) != 1 || st[0].Entries != 2 || st[0].Bytes != 20 || st[0].Puts != 3 {
		t.Fatalf("live put deltas failed: %+v", st)
	}
}

func TestGradleBranchIsolation(t *testing.T) {
	ts, _ := newCacheServer(t, map[string]fakeJob{
		"mainTok": {ID: 7, Ref: "main", DefaultBranch: "main", Source: "push"},
		"mrTok":   {ID: 7, Ref: "mr-1", DefaultBranch: "main", Source: "merge_request_event"},
	}, 1<<20)
	u := ts.URL + "/gradle/cache/" + strings.Repeat("7a", 16)
	if c, _ := req(t, "PUT", u, "mainTok", "clean-main"); c != 201 {
		t.Fatalf("main PUT: %d", c)
	}
	if c, b := req(t, "GET", u, "mrTok", ""); c != 200 || b != "clean-main" {
		t.Fatalf("MR fallback GET: %d %q", c, b)
	}
	if c, _ := req(t, "PUT", u, "mrTok", "untrusted-mr"); c != 201 {
		t.Fatalf("MR PUT: %d", c)
	}
	if c, b := req(t, "GET", u, "mainTok", ""); c != 200 || b != "clean-main" {
		t.Fatalf("main poisoned by MR gradle PUT: %d %q", c, b)
	}
	if c, b := req(t, "GET", u, "mrTok", ""); c != 200 || b != "untrusted-mr" {
		t.Fatalf("MR should read its own branch override: %d %q", c, b)
	}
}

// aged stores an entry of n bytes that was last used age ago.
func aged(t *testing.T, s *Store, ns, proto, key string, n int, age time.Duration) string {
	t.Helper()
	p, err := s.path(ns, proto, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return agedFile(t, p, n, age)
}

func agedFile(t *testing.T, p string, n int, age time.Duration) string {
	t.Helper()
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	return p
}

func there(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestTrimDeletesTheLeastRecentlyUsedDownTo85Percent(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	s.MaxSize = 1000
	// 12 entries of 100 bytes over two projects and two protocols, k00 the newest; stored in no order of age.
	var paths []string
	for i := range 12 {
		ns, proto := []string{"p1", "p2_branch"}[i%2], []string{"go", "gradle"}[i/2%2]
		paths = append(paths, aged(t, s, ns, proto, fmt.Sprintf("k%02d", (i*7)%12), 100, time.Duration(1+(i*7)%12)*time.Hour))
	}
	// What is not an entry is never counted nor deleted, however old.
	dir := filepath.Dir(paths[0])
	other := []string{agedFile(t, filepath.Join(dir, ".tmp-123"), 500, 99*time.Hour), agedFile(t, filepath.Join(s.Dir, "README.md"), 500, 99*time.Hour),
		agedFile(t, filepath.Join(filepath.Dir(dir), "stray"), 500, 99*time.Hour), agedFile(t, filepath.Join(dir, "zz-not-in-its-shard"), 500, 99*time.Hour)}
	if err := os.Symlink(other[1], filepath.Join(dir, "k0link")); err != nil {
		t.Fatal(err)
	}

	n, freed := s.Trim()
	if n != 4 || freed != 400 { // 1200 to at most 850
		t.Fatalf("evicted %d, freed %d", n, freed)
	}
	for _, p := range paths {
		if old := filepath.Base(p) >= "k08"; there(p) == old {
			t.Errorf("%s: there=%v, the four oldest and only those must go", filepath.Base(p), there(p))
		}
	}
	for _, p := range append(other, filepath.Join(dir, "k0link")) {
		if !there(p) {
			t.Errorf("%s is no entry and must stay", p)
		}
	}
	var entries, bytes int64
	for _, r := range s.ProjectStats() {
		entries, bytes = entries+r.Entries, bytes+r.Bytes
	}
	if entries != 8 || bytes != 800 {
		t.Errorf("the numbers on the page after a trim: %d entries, %d bytes", entries, bytes)
	}
	if n, freed := s.Trim(); n != 0 || freed != 0 {
		t.Errorf("under the cap nothing goes: %d %d", n, freed)
	}
}

func TestTrimIsOffWithoutMaxSizeAndNotBeforeTheCap(t *testing.T) {
	for _, max := range []int64{0, 1000} { // 1000 bytes are not over 1000
		s := NewStore(t.TempDir(), 1<<20)
		s.MaxSize = max
		for i := range 10 {
			aged(t, s, "p1", "go", fmt.Sprintf("k%02d", i), 100, time.Hour)
		}
		if n, freed := s.Trim(); n != 0 || freed != 0 {
			t.Errorf("max %d: evicted %d, freed %d", max, n, freed)
		}
	}
}

func TestTrimKeepsWhatWasUsedInTheLastTwoMinutes(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	s.MaxSize = 100
	old := aged(t, s, "p1", "go", "k-old", 100, 3*time.Minute)
	read := aged(t, s, "p1", "go", "k-read", 100, 48*time.Hour)
	recent := aged(t, s, "p1", "go", "k-recent", 100, time.Minute)
	f, _, err := s.Open("p1", "go", "k-read") // a hit makes the oldest one the newest
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if n, freed := s.Trim(); n != 1 || freed != 100 || there(old) || !there(read) || !there(recent) {
		t.Fatalf("evicted %d (%d bytes): old=%v read=%v recent=%v", n, freed, there(old), there(read), there(recent))
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out: " + what)
		}
	}
}

func (s *Store) idle() bool { s.mu.Lock(); defer s.mu.Unlock(); return !s.trimming }

// Nobody has opened a page here, so the store was never counted: the cap must hold all the same.
func TestPutStartsATrimAndDoesNotWaitForIt(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	s.MaxSize = 1000
	for i := range 12 {
		aged(t, s, "p1", "go", fmt.Sprintf("k%02d", i), 100, time.Duration(1+i)*time.Hour)
	}
	gate := make(chan struct{})
	s.Now = func() time.Time { <-gate; return time.Now() } // the trim hangs on its first question
	put := make(chan error, 1)
	go func() { put <- s.Put("p1", "go", "new", strings.NewReader("x"), 1) }()
	select {
	case err := <-put:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		close(gate)
		t.Fatal("the Put waited for the trim")
	}
	if s.idle() {
		t.Fatal("the Put started no trim")
	}
	if n, _ := s.Trim(); n != 0 { // it would hang too, if it did not see the one that runs
		t.Fatalf("two trims at once: %d", n)
	}
	close(gate)
	waitFor(t, "the trim to end", s.idle)
	if there(filepath.Join(s.Dir, "p1", "go", "k1", "k11")) || !there(filepath.Join(s.Dir, "p1", "go", "k0", "k00")) {
		t.Error("the oldest entry must be gone and the newest kept")
	}
	if st := s.Stats(); len(st) != 1 || st[0].Bytes > 850 || st[0].Bytes < 700 {
		t.Errorf("%+v", st)
	}
}

func TestPutStartsATrimAtMostEveryTwoMinutes(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	s.MaxSize = 1000
	now := time.Now()
	s.Now = func() time.Time { return now }
	put := func(key string, n int) {
		t.Helper()
		body := make([]byte, n)
		rand.Read(body) // does not shrink
		if err := s.Put("p1", "go", key, bytes.NewReader(body), int64(n)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the trim to end", s.idle)
	}
	put("a0", 10) // the first one counts the store
	old := aged(t, s, "p1", "go", "old", 10, time.Hour)
	put("a1", 900)
	put("a2", 900)
	if !there(old) {
		t.Fatal("a second trim within two minutes")
	}
	now = now.Add(trimEvery)
	put("a3", 10)
	if there(old) {
		t.Fatal("over the cap and two minutes on: the store must be trimmed")
	}
}
