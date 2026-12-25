package buildcache

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

type fakeJob struct {
	ID            int64
	Ref           string
	DefaultBranch string
	Tag           bool
	Source        string
}

func newCacheServer(t *testing.T, tokens map[string]fakeJob, maxEntry int64) (*httptest.Server, *Service) {
	t.Helper()
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j, ok := tokens[r.Header.Get("JOB-TOKEN")]
		if !ok {
			http.Error(w, "no", 401)
			return
		}
		if r.URL.Path == "/api/v4/job" {
			pipeline := map[string]any{"project_id": j.ID}
			if j.Source != "" {
				pipeline["source"] = j.Source
			}
			body := map[string]any{"status": "running", "pipeline": pipeline}
			if j.Ref != "" {
				body["ref"] = j.Ref
			}
			if j.Tag {
				body["tag"] = true
			}
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		pr := map[string]any{"path_with_namespace": "g/p"}
		if j.DefaultBranch != "" {
			pr["default_branch"] = j.DefaultBranch
		}
		_ = json.NewEncoder(w).Encode(pr)
	}))
	t.Cleanup(gl.Close)
	v := memo.NewVerifier(func() string { return gl.URL })
	svc := NewService(t.TempDir(), maxEntry, v)
	mux := http.NewServeMux()
	svc.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, svc
}

func TestGoCacheHTTPAuthIsolationAndFailOpen(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 10}, "tB": {ID: 20}}, 1<<20)
	key := strings.Repeat("a", 64) + ".o"

	// Put via JOB-TOKEN header under project 10.
	req, _ := http.NewRequest("PUT", ts.URL+"/go/cache/"+key, strings.NewReader("compiled-object"))
	req.Header.Set("JOB-TOKEN", "tA")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("PUT tA: %d", resp.StatusCode)
	}

	// HEAD and GET by project 10 succeed.
	req, _ = http.NewRequest("HEAD", ts.URL+"/go/cache/"+key, nil)
	req.Header.Set("JOB-TOKEN", "tA")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength != int64(len("compiled-object")) {
		t.Fatalf("HEAD tA: %d len=%d", resp.StatusCode, resp.ContentLength)
	}

	req, _ = http.NewRequest("GET", ts.URL+"/go/cache/"+key, nil)
	req.Header.Set("JOB-TOKEN", "tA")
	resp, _ = http.DefaultClient.Do(req)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(got) != "compiled-object" {
		t.Fatalf("GET tA: %d %q", resp.StatusCode, got)
	}

	// Project 20 cannot see project 10's entry (isolated namespaces).
	req, _ = http.NewRequest("GET", ts.URL+"/go/cache/"+key, nil)
	req.Header.Set("JOB-TOKEN", "tB")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GET tB across projects: %d, want 404", resp.StatusCode)
	}

	// Bad token fails open on GET (404) and fails closed on PUT (401).
	req, _ = http.NewRequest("GET", ts.URL+"/go/cache/"+key, nil)
	req.Header.Set("JOB-TOKEN", "nope")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GET bad token: %d, want 404", resp.StatusCode)
	}
	req, _ = http.NewRequest("PUT", ts.URL+"/go/cache/"+key, strings.NewReader("x"))
	req.Header.Set("JOB-TOKEN", "nope")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("PUT bad token: %d, want 401", resp.StatusCode)
	}

	// Stats track the "go" protocol.
	found := false
	for _, st := range svc.Store.Stats() {
		if st.Proto == GoProto {
			found = true
			if st.Puts != 1 || st.Hits != 1 || st.Entries != 1 {
				t.Errorf("unexpected go stats: %+v", st)
			}
		}
	}
	if !found {
		t.Fatal("go protocol missing from Store.Stats()")
	}
}

// getThenPut asks for an action, waits for the answer, then puts it and closes, as the go command
// does. Requests run at the same time, so a put sent without waiting can be stored before the get
// looks. It returns every response, the handshake first.
func getThenPut(opts GoCacheProgOpts, aid, oid, payload []byte) ([]progResponse, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := RunGoCacheProg(context.Background(), opts, inR, outW)
		inR.Close()
		outW.Close()
		done <- err
	}()
	enc, dec := json.NewEncoder(inW), json.NewDecoder(outR)
	var resps []progResponse
	for {
		var r progResponse
		if dec.Decode(&r) != nil {
			return resps, <-done
		}
		resps = append(resps, r)
		// Written from goroutines: the pipes hold nothing, so the answers must be read meanwhile.
		switch {
		case r.KnownCommands != nil:
			go func() { _ = enc.Encode(progRequest{ID: 1, Command: "get", ActionID: aid}) }()
		case r.ID == 1:
			go func() {
				_ = enc.Encode(progRequest{ID: 2, Command: "put", ActionID: aid, OutputID: oid, BodySize: int64(len(payload))})
				_ = enc.Encode(payload)
				_ = enc.Encode(progRequest{ID: 3, Command: "close"})
			}()
		}
	}
}

func TestGoCacheProgRoundTripAcrossTwoHosts(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 10}}, 10<<20)

	aid := sha256.Sum256([]byte("action-1"))
	oid := sha256.Sum256([]byte("output-1"))
	payload := []byte("hello compiled package bytes")

	// Host 1: get (miss), put (uploads to server), close (drains upload).
	resps1, err := getThenPut(GoCacheProgOpts{Dir: t.TempDir(), Server: ts.URL, Token: "tA"}, aid[:], oid[:], payload)
	if err != nil {
		t.Fatalf("host1 RunGoCacheProg: %v", err)
	}
	if len(resps1) != 4 || len(resps1[0].KnownCommands) != 3 {
		t.Fatalf("host1 responses: %+v", resps1)
	}
	byID1 := map[int64]progResponse{}
	for _, r := range resps1[1:] {
		byID1[r.ID] = r
	}
	if !byID1[1].Miss {
		t.Fatalf("host1 get should miss: %+v", byID1[1])
	}
	if byID1[2].DiskPath == "" || byID1[2].Err != "" {
		t.Fatalf("host1 put failed: %+v", byID1[2])
	}

	// Host 2: completely empty local cache dir, read-only mode -> must hit remote cache!
	var in2 bytes.Buffer
	enc2 := json.NewEncoder(&in2)
	_ = enc2.Encode(progRequest{ID: 10, Command: "get", ActionID: aid[:]})
	_ = enc2.Encode(progRequest{ID: 11, Command: "close"})

	var out2 bytes.Buffer
	dir2 := t.TempDir()
	if err := RunGoCacheProg(context.Background(), GoCacheProgOpts{
		Dir: dir2, Server: ts.URL, Token: "tA", ReadOnly: true,
	}, &in2, &out2); err != nil {
		t.Fatalf("host2 RunGoCacheProg: %v", err)
	}
	resps2 := decodeResponses(t, &out2)
	byID2 := map[int64]progResponse{}
	for _, r := range resps2[1:] {
		byID2[r.ID] = r
	}
	hit := byID2[10]
	if hit.Miss || hit.Err != "" || !bytes.Equal(hit.OutputID, oid[:]) || hit.Size != int64(len(payload)) {
		t.Fatalf("host2 expected remote hit, got: %+v", hit)
	}
	gotBytes, err := os.ReadFile(hit.DiskPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("host2 disk file mismatch: err=%v got=%q", err, gotBytes)
	}

	// One lookup is one hit or one miss, though it reads the action and the output.
	for _, st := range svc.Store.Stats() {
		if st.Proto == GoProto && (st.Hits != 1 || st.Misses != 1) {
			t.Fatalf("expected 1 miss (host1) and 1 hit (host2), got %+v", st)
		}
	}
}

func TestGoCacheProgFailsOpenWhenServerDown(t *testing.T) {
	// Closed server -> unreachable.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()

	aid := sha256.Sum256([]byte("action-down"))
	oid := sha256.Sum256([]byte("output-down"))
	payload := []byte("local-still-works")

	resps, err := getThenPut(GoCacheProgOpts{
		Dir: t.TempDir(), Server: dead.URL, Token: "tA", DrainWait: 2 * time.Second,
	}, aid[:], oid[:], payload)
	if err != nil {
		t.Fatalf("must fail open when server is down: %v", err)
	}
	if len(resps) != 4 {
		t.Fatalf("responses when server down: %+v", resps)
	}
	byID := map[int64]progResponse{}
	for _, r := range resps[1:] {
		byID[r.ID] = r
	}
	if !byID[1].Miss || byID[2].Err != "" || byID[2].DiskPath == "" {
		t.Fatalf("unexpected responses when server down: %+v", byID)
	}
}

// TestGoCacheProgEndToEndWithGoToolchain builds a real Go package twice using two completely separate
// empty local GOCACHE dirs backed by one Silo buildcache server, verifying the second build gets remote hits.
func TestGoCacheProgEndToEndWithGoToolchain(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not in PATH")
	}
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 42}}, 50<<20)

	// Build a tiny helper binary that invokes RunGoCacheProg directly.
	bin := filepath.Join(t.TempDir(), "silo-bin")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/silo")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build silo: %v\n%s", err, out)
	}

	// Minimal Go module to compile.
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/tiny\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte("package main\nfunc main() { println(42) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runBuild := func(localCache string) {
		t.Helper()
		c := exec.Command("go", "build", "-o", filepath.Join(t.TempDir(), "tiny"), ".")
		c.Dir = modDir
		c.Env = append(os.Environ(),
			"GOCACHE="+localCache,
			"GOCACHEPROG="+bin+" gocacheprog --dir "+localCache+" --server "+ts.URL,
			"CI_JOB_TOKEN=tA",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("go build failed: %v\n%s", err, out)
		}
	}

	// Build 1: cold local + cold remote -> populates remote cache.
	runBuild(t.TempDir())
	var putsAfter1 int64
	for _, st := range svc.Store.Stats() {
		if st.Proto == GoProto {
			putsAfter1 = st.Puts
		}
	}
	if putsAfter1 == 0 {
		t.Fatal("build 1 did not upload any objects to remote Go build cache")
	}

	// Build 2: brand new empty local cache -> must pull from remote cache!
	runBuild(t.TempDir())
	var hitsAfter2 int64
	for _, st := range svc.Store.Stats() {
		if st.Proto == GoProto {
			hitsAfter2 = st.Hits
		}
	}
	if hitsAfter2 == 0 {
		t.Fatal("build 2 got 0 remote cache hits from build 1")
	}
}

func decodeResponses(t *testing.T, r io.Reader) []progResponse {
	t.Helper()
	var out []progResponse
	dec := json.NewDecoder(r)
	for {
		var resp progResponse
		if err := dec.Decode(&resp); err != nil {
			if err == io.EOF {
				return out
			}
			t.Fatal(err)
		}
		out = append(out, resp)
	}
}

func TestGoCacheGzipWireCompressionAndLimits(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 10}}, 8<<10) // 8 KiB max entry
	key := strings.Repeat("c", 64) + ".o"
	payload := bytes.Repeat([]byte("compiled-go-archive-"), 200) // 4000 bytes, highly compressible

	// Gzipped PUT stores the uncompressed bytes on disk.
	var gzBuf bytes.Buffer
	gzw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	_, _ = gzw.Write(payload)
	_ = gzw.Close()
	if gzBuf.Len() >= len(payload)/5 {
		t.Fatalf("expected strong compression, got %d vs %d", gzBuf.Len(), len(payload))
	}
	req, _ := http.NewRequest("PUT", ts.URL+"/go/cache/"+key, bytes.NewReader(gzBuf.Bytes()))
	req.Header.Set("JOB-TOKEN", "tA")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("gzip PUT: %d", resp.StatusCode)
	}

	// Raw HTTP GET with Accept-Encoding: gzip (DisableCompression: true so we inspect wire encoding).
	rawClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, _ = http.NewRequest("GET", ts.URL+"/go/cache/"+key, nil)
	req.Header.Set("JOB-TOKEN", "tA")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
		resp.Body.Close()
		t.Fatalf("expected gzipped GET response, got status=%d encoding=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}
	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		resp.Body.Close()
		t.Fatalf("gzip.NewReader: %v", err)
	}
	got, err := io.ReadAll(gzr)
	gzr.Close()
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("decompressed GET mismatch: err=%v len=%d", err, len(got))
	}

	// Zip bomb (small compressed body that expands past MaxEntry = 8 KiB) must be rejected with 413.
	var bombBuf bytes.Buffer
	gzw, _ = gzip.NewWriterLevel(&bombBuf, gzip.BestSpeed)
	_, _ = gzw.Write(bytes.Repeat([]byte("A"), 32<<10))
	_ = gzw.Close()
	req, _ = http.NewRequest("PUT", ts.URL+"/go/cache/"+strings.Repeat("d", 64)+".o", bytes.NewReader(bombBuf.Bytes()))
	req.Header.Set("JOB-TOKEN", "tA")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized gzip PUT: %d, want 413", resp.StatusCode)
	}

	// Corrupt gzip body must return 400.
	req, _ = http.NewRequest("PUT", ts.URL+"/go/cache/"+strings.Repeat("e", 64)+".o", strings.NewReader("not-gzip"))
	req.Header.Set("JOB-TOKEN", "tA")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad gzip PUT: %d, want 400", resp.StatusCode)
	}

	// Verify RunGoCacheProg actually uses gzip on PUT and works end-to-end with a >1 KiB blob.
	var sawGzipPut atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.Header.Get("Content-Encoding") == "gzip" {
			sawGzipPut.Store(true)
		}
		mux := http.NewServeMux()
		svc.Register(mux)
		mux.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	aid := sha256.Sum256([]byte("gz-action"))
	oid := sha256.Sum256([]byte("gz-output"))
	var in1, out1 bytes.Buffer
	enc := json.NewEncoder(&in1)
	_ = enc.Encode(progRequest{ID: 1, Command: "put", ActionID: aid[:], OutputID: oid[:], BodySize: int64(len(payload))})
	_ = enc.Encode(payload)
	_ = enc.Encode(progRequest{ID: 2, Command: "close"})
	if err := RunGoCacheProg(context.Background(), GoCacheProgOpts{
		Dir: t.TempDir(), Server: proxy.URL, Token: "tA",
	}, &in1, &out1); err != nil {
		t.Fatalf("host1 gzip RunGoCacheProg: %v", err)
	}
	if !sawGzipPut.Load() {
		t.Fatal("expected RunGoCacheProg to send Content-Encoding: gzip for compressible >=1KiB blob")
	}
	var in2, out2 bytes.Buffer
	enc2 := json.NewEncoder(&in2)
	_ = enc2.Encode(progRequest{ID: 1, Command: "get", ActionID: aid[:]})
	_ = enc2.Encode(progRequest{ID: 2, Command: "close"})
	if err := RunGoCacheProg(context.Background(), GoCacheProgOpts{
		Dir: t.TempDir(), Server: proxy.URL, Token: "tA", ReadOnly: true,
	}, &in2, &out2); err != nil {
		t.Fatalf("host2 gzip RunGoCacheProg: %v", err)
	}
	resps := decodeResponses(t, &out2)
	if len(resps) < 2 || resps[1].Miss || resps[1].Size != int64(len(payload)) {
		t.Fatalf("host2 gzip hit mismatch: %+v", resps)
	}
	gotDisk, err := os.ReadFile(resps[1].DiskPath)
	if err != nil || !bytes.Equal(gotDisk, payload) {
		t.Fatalf("host2 gzip disk content mismatch: err=%v len=%d", err, len(gotDisk))
	}
}

func TestGoCacheBranchIsolation(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{
		"mainTok": {ID: 10, Ref: "main", DefaultBranch: "main", Source: "push"},
		"mrTok":   {ID: 10, Ref: "feat/x", DefaultBranch: "main", Source: "merge_request_event"},
		"featTok": {ID: 10, Ref: "feat/y", DefaultBranch: "main", Source: "push"},
	}, 1<<20)

	do := func(method, key, tok, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+"/go/cache/"+key, strings.NewReader(body))
		req.Header.Set("JOB-TOKEN", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	kMain := strings.Repeat("1", 64) + ".o"
	kBranch := strings.Repeat("2", 64) + ".o"

	// 1. Default branch populates primary namespace p10.
	if c, _ := do("PUT", kMain, "mainTok", "from-main"); c != 201 {
		t.Fatalf("main PUT: %d", c)
	}
	// 2. MR pipeline reads main's warm cache via fallback (single hit, zero misses!).
	if c, b := do("GET", kMain, "mrTok", ""); c != 200 || b != "from-main" {
		t.Fatalf("MR fallback GET: %d %q", c, b)
	}
	// 3. MR pipeline writes to p10_branch, NOT p10; main cannot see it (no poisoning!).
	if c, _ := do("PUT", kBranch, "mrTok", "from-mr"); c != 201 {
		t.Fatalf("MR PUT: %d", c)
	}
	if c, _ := do("PUT", kMain, "mrTok", "poisoned-main"); c != 201 {
		t.Fatalf("MR overwrite PUT: %d", c)
	}
	if c, b := do("GET", kMain, "mainTok", ""); c != 200 || b != "from-main" {
		t.Fatalf("main was poisoned by MR write: %d %q", c, b)
	}
	if c, _ := do("GET", kBranch, "mainTok", ""); c != 404 {
		t.Fatalf("main saw branch-only entry: %d", c)
	}
	// 4. Another feature branch shares p10_branch and sees the branch entry.
	if c, b := do("GET", kBranch, "featTok", ""); c != 200 || b != "from-mr" {
		t.Fatalf("feature branch GET: %d %q", c, b)
	}

	// Verify hit/miss counters were not double-counted across fallback namespaces:
	// GETs above: 1) kMain mrTok -> hit, 2) kMain mainTok -> hit, 3) kBranch mainTok -> miss, 4) kBranch featTok -> hit.
	for _, st := range svc.Store.Stats() {
		if st.Proto == GoProto {
			if st.Hits != 3 || st.Misses != 1 {
				t.Errorf("expected 3 hits and 1 miss (no double-count), got %+v", st)
			}
		}
	}
}
