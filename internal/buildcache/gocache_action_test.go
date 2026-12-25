package buildcache

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	actAID = bytes.Repeat([]byte{0xaa}, 32)
	actOID = bytes.Repeat([]byte{0xbb}, 32)
)

// putAction stores an action and, unless out is nil, its output, as an upload of silo gocacheprog does.
func putAction(t *testing.T, s *Store, ns string, meta goActionMeta, out []byte) {
	t.Helper()
	raw, _ := json.Marshal(meta)
	if err := s.Put(ns, GoProto, hex.EncodeToString(actAID)+".a", bytes.NewReader(raw), -1); err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := s.Put(ns, GoProto, hex.EncodeToString(actOID)+".o", bytes.NewReader(out), -1); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoActionAnswersWithTheOutput(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}, "tB": {ID: 2}, "mr": {ID: 1, Source: "merge_request_event"}}, 1<<20)
	out := bytes.Repeat([]byte("package "), 5000)
	at := time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)
	meta := goActionMeta{OutputID: hex.EncodeToString(actOID), Size: int64(len(out)), Time: at}
	putAction(t, svc.Store, "p1", meta, out)
	url := ts.URL + "/go/cache/action/" + hex.EncodeToString(actAID)

	for _, tok := range []string{"tA", "mr"} { // a merge request reads the default branch's
		resp, b := do(t, "GET", url, map[string]string{"JOB-TOKEN": tok}, nil)
		h := resp.Header
		if resp.StatusCode != 200 || !bytes.Equal(b, out) || h.Get("X-Silo-Output-ID") != meta.OutputID || h.Get("X-Silo-Output-Size") != "40000" ||
			h.Get("X-Silo-Output-Time") != "2026-01-02T03:04:05.000000678Z" || h.Get("Content-Encoding") != "" {
			t.Fatalf("%s: %d %v", tok, resp.StatusCode, h)
		}
	}
	resp, wire := do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA", "Accept-Encoding": "gzip"}, nil)
	if resp.Header.Get("Content-Encoding") != "gzip" || len(wire) >= len(out)/5 || resp.Header.Get("X-Silo-Output-Size") != "40000" {
		t.Fatalf("gzip: %d bytes, %v", len(wire), resp.Header)
	}

	miss := func(what, tok, u string) {
		t.Helper()
		if resp, _ := do(t, "GET", u, map[string]string{"JOB-TOKEN": tok}, nil); resp.StatusCode != 404 || resp.Header.Get("X-Silo-Action-Miss") != "1" {
			t.Errorf("%s: %d %v", what, resp.StatusCode, resp.Header)
		}
	}
	miss("another project", "tB", url)
	miss("bad token", "bad", url)
	miss("no such action", "tA", ts.URL+"/go/cache/action/"+strings.Repeat("cc", 32))
	miss("bad id", "tA", ts.URL+"/go/cache/action/..%2f..%2fx")
	meta.Size++
	putAction(t, svc.Store, "p1", meta, nil)
	miss("output of another size", "tA", url)
	for _, id := range []string{"", "zz", "../../x", "aa\r\nX-Evil: 1", strings.Repeat("dd", 32)} {
		putAction(t, svc.Store, "p1", goActionMeta{OutputID: id, Size: 1}, nil)
		miss("output id "+id, "tA", url)
	}
}

// recorder counts the requests that pass through to a handler.
type recorder struct {
	mu    sync.Mutex
	paths []string
	next  http.Handler
}

func (c *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.paths = append(c.paths, r.Method+" "+r.URL.Path)
	c.mu.Unlock()
	c.next.ServeHTTP(w, r)
}

func (c *recorder) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := strings.Join(c.paths, "\n")
	c.paths = nil
	return s
}

func progGet(t *testing.T, dir, url string, ids ...[]byte) map[int64]progResponse {
	t.Helper()
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	for i, id := range ids {
		_ = enc.Encode(progRequest{ID: int64(i + 1), Command: "get", ActionID: id})
	}
	_ = enc.Encode(progRequest{ID: 99, Command: "close"})
	// one worker: the requests come one after the other
	if err := RunGoCacheProg(context.Background(), GoCacheProgOpts{Dir: dir, Server: url, Token: "tA", ReadOnly: true, Workers: 1}, &in, &out); err != nil {
		t.Fatal(err)
	}
	got := map[int64]progResponse{}
	for _, r := range decodeResponses(t, &out)[1:] {
		got[r.ID] = r
	}
	return got
}

func TestGoCacheProgAsksOnce(t *testing.T) {
	_, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	mux := http.NewServeMux()
	svc.Register(mux)
	rec := &recorder{next: mux}
	ts := httptest.NewServer(rec)
	defer ts.Close()

	out := bytes.Repeat([]byte("package "), 5000)
	at := time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)
	putAction(t, svc.Store, "p1", goActionMeta{OutputID: hex.EncodeToString(actOID), Size: int64(len(out)), Time: at}, out)
	aid := hex.EncodeToString(actAID)

	dir := t.TempDir()
	hit := progGet(t, dir, ts.URL, actAID)[1]
	if hit.Miss || hit.Size != int64(len(out)) || !bytes.Equal(hit.OutputID, actOID) || hit.Time == nil || !hit.Time.Equal(at) {
		t.Fatalf("hit: %+v", hit)
	}
	if b, err := os.ReadFile(hit.DiskPath); err != nil || !bytes.Equal(b, out) {
		t.Fatalf("on disk: %v", err)
	}
	if got := rec.take(); got != "GET /go/cache/action/"+aid {
		t.Errorf("a hit takes one request, got\n%s", got)
	}
	if again := progGet(t, dir, ts.URL, actAID)[1]; again.Miss || !again.Time.Equal(at) || rec.take() != "" {
		t.Errorf("the second time it is local: %+v", again)
	}
	other := bytes.Repeat([]byte{0xcc}, 32)
	if r := progGet(t, dir, ts.URL, other)[1]; !r.Miss {
		t.Errorf("%+v", r)
	}
	if got := rec.take(); got != "GET /go/cache/action/"+strings.Repeat("cc", 32) {
		t.Errorf("a miss takes one request, got\n%s", got)
	}
	// the output is here, only the action is not: nothing is written again
	os.Remove((&goCacheProg{opts: GoCacheProgOpts{Dir: dir}}).actionPath(aid))
	if r := progGet(t, dir, ts.URL, actAID)[1]; r.Miss || r.DiskPath != hit.DiskPath {
		t.Errorf("%+v", r)
	}
}

func TestGoCacheProgWithAServerWithoutTheActionEndpoint(t *testing.T) {
	_, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	old := http.NewServeMux()
	svc.route(old, "/go/cache/{key}", GoProto, octetStream, func(r *http.Request) string { return r.PathValue("key") })
	rec := &recorder{next: old}
	ts := httptest.NewServer(rec)
	defer ts.Close()
	out := []byte("package")
	putAction(t, svc.Store, "p1", goActionMeta{OutputID: hex.EncodeToString(actOID), Size: int64(len(out))}, out)

	other := bytes.Repeat([]byte{0xcc}, 32)
	got := progGet(t, t.TempDir(), ts.URL, actAID, other)
	if got[1].Miss || got[1].Size != 7 || !got[2].Miss {
		t.Fatalf("%+v", got)
	}
	if n := strings.Count(rec.take(), "/action/"); n != 1 {
		t.Errorf("the endpoint was tried %d times, once is enough to know", n)
	}
}

func TestGoCacheProgRefusesABadAnswer(t *testing.T) {
	good := map[string]string{hdrOutputID: hex.EncodeToString(actOID), hdrOutputSize: "4", hdrOutputTime: "2026-01-02T03:04:05Z"}
	for name, change := range map[string][2]string{"none": {}, "id": {hdrOutputID, "../../../x"}, "no id": {hdrOutputID, ""}, "size": {hdrOutputSize, "5"}, "negative size": {hdrOutputSize, "-1"}, "time": {hdrOutputTime, "now"}} {
		requests := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			for k, v := range good {
				w.Header().Set(k, v)
			}
			if change[0] != "" {
				w.Header().Set(change[0], change[1])
			}
			_, _ = w.Write([]byte("body"))
		}))
		r := progGet(t, t.TempDir(), ts.URL, actAID)[1]
		ts.Close()
		if r.Miss != (name != "none") || requests != 1 {
			t.Errorf("%s: %d requests, %+v", name, requests, r)
		}
	}
}
