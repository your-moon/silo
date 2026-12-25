package buildcache

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const putTime = "2026-01-02T03:04:05.000000678Z"

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := gzipTo(&buf, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func putHeaders(tok string, more ...string) map[string]string {
	h := map[string]string{"JOB-TOKEN": tok, hdrOutputID: hex.EncodeToString(actOID), hdrOutputTime: putTime}
	for i := 0; i < len(more); i += 2 {
		h[more[i]] = more[i+1]
	}
	return h
}

func branchJobs() map[string]fakeJob {
	return map[string]fakeJob{
		"main": {ID: 10, Ref: "main", DefaultBranch: "main", Source: "push"},
		"mr":   {ID: 10, Ref: "feat", DefaultBranch: "main", Source: "merge_request_event"},
	}
}

func TestGoPutActionStoresBothInOneRequest(t *testing.T) {
	out := bytes.Repeat([]byte("package "), 5000)
	for name, tc := range map[string]struct {
		body []byte
		more []string
	}{
		"plain":               {out, nil},
		"gzip":                {gz(t, out), []string{"Content-Encoding", "gzip"}},
		"gzip and size":       {gz(t, out), []string{"Content-Encoding", "gzip", hdrOutputSize, "40000"}},
		"an empty output":     {nil, nil},
		"has-output is not 1": {out, []string{hdrHasOutput, "0"}},
	} {
		t.Run(name, func(t *testing.T) {
			ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
			url := ts.URL + "/go/cache/action/" + hex.EncodeToString(actAID)
			if resp, b := do(t, "PUT", url, putHeaders("tA", tc.more...), tc.body); resp.StatusCode != 201 {
				t.Fatalf("%d %s", resp.StatusCode, b)
			}
			want := out
			if tc.body == nil {
				want = nil
			}
			resp, b := do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA"}, nil)
			if resp.StatusCode != 200 || !bytes.Equal(b, want) || resp.Header.Get(hdrOutputTime) != putTime || resp.Header.Get(hdrOutputSize) != strconv.Itoa(len(want)) {
				t.Fatalf("%d %v", resp.StatusCode, resp.Header)
			}
			if st := svc.Store.Stats(); len(st) != 1 || st[0].Hits != 1 || st[0].Misses != 0 || st[0].Puts != 2 {
				t.Errorf("one lookup is one hit: %+v", st)
			}
		})
	}
}

func TestGoActionCountsOneMissPerLookup(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	url := ts.URL + "/go/cache/action/" + hex.EncodeToString(actAID)
	do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA"}, nil)
	putAction(t, svc.Store, "p1", goActionMeta{OutputID: hex.EncodeToString(actOID), Size: 3}, nil)
	do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA"}, nil) // the action is there, its output is not
	do(t, "GET", url, map[string]string{"JOB-TOKEN": "bad"}, nil)
	if st := svc.Store.Stats(); len(st) != 1 || st[0].Hits != 0 || st[0].Misses != 3 {
		t.Errorf("%+v", st)
	}
	if st := svc.Store.ProjectStats(); len(st) != 1 || st[0].Namespace != "p1" || st[0].Misses != 2 {
		t.Errorf("a caller nobody knows belongs to no project: %+v", st)
	}
}

func TestGoPutActionDoesNotStoreAnOutputTwice(t *testing.T) {
	ts, svc := newCacheServer(t, branchJobs(), 1<<20)
	out := bytes.Repeat([]byte("package "), 5000)
	aid, other := hex.EncodeToString(actAID), strings.Repeat("cc", 32)
	put := func(tok, aid string, body []byte, more ...string) int {
		t.Helper()
		resp, _ := do(t, "PUT", ts.URL+"/go/cache/action/"+aid, putHeaders(tok, more...), body)
		return resp.StatusCode
	}
	has := func(ns, key string) bool { _, err := svc.Store.Stat(ns, GoProto, key); return err == nil }
	oKey := hex.EncodeToString(actOID) + ".o"

	// a branch's output is never good enough for the default branch
	if c := put("mr", other, []byte("branch")); c != 201 || !has("p10_branch", oKey) {
		t.Fatalf("%d", c)
	}
	if c := put("main", aid, nil, hdrHasOutput, "1"); c != 412 || has("p10", aid+".a") {
		t.Fatalf("the default branch was given a branch's output: %d", c)
	}
	if c := put("main", aid, out); c != 201 || !has("p10", oKey) {
		t.Fatalf("%d", c)
	}
	if err := os.RemoveAll(filepath.Join(svc.Store.Dir, "p10_branch")); err != nil {
		t.Fatal(err)
	}

	// the default branch's is, for a branch: its action goes to its own namespace, and eviction sees the use
	oPath := filepath.Join(svc.Store.Dir, "p10", GoProto, oKey[:2], oKey)
	for name, tc := range map[string]struct {
		body []byte
		more []string
	}{
		"plain":      {out, nil},
		"gzip":       {gz(t, out), []string{"Content-Encoding", "gzip"}},
		"has output": {nil, []string{hdrHasOutput, "1", hdrOutputSize, "40000"}},
	} {
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(oPath, old, old); err != nil {
			t.Fatal(err)
		}
		if c := put("mr", other, tc.body, tc.more...); c != 201 || has("p10_branch", oKey) || !has("p10_branch", other+".a") || has("p10", other+".a") {
			t.Errorf("%s: %d", name, c)
		}
		if fi, err := os.Stat(oPath); err != nil || time.Since(fi.ModTime()) > time.Hour {
			t.Errorf("%s: the output in use looks unused: %v", name, err)
		}
		resp, b := do(t, "GET", ts.URL+"/go/cache/action/"+other, map[string]string{"JOB-TOKEN": "mr"}, nil)
		if resp.StatusCode != 200 || !bytes.Equal(b, out) {
			t.Errorf("%s: GET %d", name, resp.StatusCode)
		}
		os.RemoveAll(filepath.Join(svc.Store.Dir, "p10_branch"))
	}

	// one of another size is not the same output
	if c := put("mr", other, nil, hdrHasOutput, "1", hdrOutputSize, "5"); c != 412 {
		t.Errorf("another size: %d", c)
	}
	if c := put("mr", other, gz(t, []byte("other")), "Content-Encoding", "gzip"); c != 409 || has("p10_branch", other+".a") {
		t.Errorf("another size, found out at the end: %d", c)
	}
	if c := put("mr", other, []byte("other")); c != 201 || !has("p10_branch", oKey) {
		t.Errorf("another size: %d", c)
	}
	if _, b := do(t, "GET", ts.URL+"/go/cache/action/"+other, map[string]string{"JOB-TOKEN": "mr"}, nil); string(b) != "other" {
		t.Errorf("%q", b)
	}
}

func TestGoPutActionRefuses(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 100)
	aid := hex.EncodeToString(actAID)
	big := bytes.Repeat([]byte("a"), 5000)
	check := func(when string) {
		for name, tc := range map[string]struct {
			aid  string
			hdr  map[string]string
			body []byte
			want int
		}{
			"bad token":       {aid, putHeaders("nope"), []byte("x"), 401},
			"bad action id":   {"..%2f..%2fx", putHeaders("tA"), []byte("x"), 400},
			"no output id":    {aid, putHeaders("tA", hdrOutputID, ""), []byte("x"), 400},
			"a path":          {aid, putHeaders("tA", hdrOutputID, "../../x"), []byte("x"), 400},
			"an id too long":  {aid, putHeaders("tA", hdrOutputID, strings.Repeat("ab", 100)), []byte("x"), 400},
			"no time":         {aid, putHeaders("tA", hdrOutputTime, ""), []byte("x"), 400},
			"negative size":   {aid, putHeaders("tA", hdrOutputSize, "-1"), []byte("x"), 400},
			"wrong size":      {aid, putHeaders("tA", hdrOutputSize, "7"), []byte("short"), 400},
			"too large":       {aid, putHeaders("tA"), big, 413},
			"a zip bomb":      {aid, putHeaders("tA", "Content-Encoding", "gzip"), gz(t, big), 413},
			"no gzip":         {aid, putHeaders("tA", "Content-Encoding", "gzip"), []byte("not gzip at all"), 400},
			"gzip cut off":    {aid, putHeaders("tA", "Content-Encoding", "gzip"), gz(t, []byte("payload"))[:15], 400},
			"nothing to have": {aid, putHeaders("tA", hdrHasOutput, "1", hdrOutputID, strings.Repeat("dd", 32)), nil, 412},
		} {
			if resp, b := do(t, "PUT", ts.URL+"/go/cache/action/"+tc.aid, tc.hdr, tc.body); resp.StatusCode != tc.want {
				t.Errorf("%s, %s: %d %s, want %d", when, name, resp.StatusCode, b, tc.want)
			}
		}
		if _, err := svc.Store.Stat("p1", GoProto, aid+".a"); err == nil {
			t.Errorf("%s: a refused upload left an action", when)
		}
	}
	check("empty store")
	if err := svc.Store.Put("p1", GoProto, hex.EncodeToString(actOID)+".o", strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}
	check("output stored")
}

// progPut puts one action per output, one after the other, and returns the totals.
func progPut(t *testing.T, opts GoCacheProgOpts, outputs ...string) GoCacheProgStats {
	t.Helper()
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	for i, o := range outputs {
		aid := bytes.Repeat([]byte{byte(i >> 8), byte(i)}, 16)
		oid := bytes.Repeat([]byte(fmt.Sprintf("%-16.16s", o)), 2)
		_ = enc.Encode(progRequest{ID: int64(i + 1), Command: "put", ActionID: aid, OutputID: oid, BodySize: int64(len(o))})
		if len(o) > 0 {
			_ = enc.Encode([]byte(o))
		}
	}
	_ = enc.Encode(progRequest{ID: 9999, Command: "close"})
	var st GoCacheProgStats
	calls := 0
	opts.Token = "tA"
	if opts.Dir == "" {
		opts.Dir = t.TempDir()
	}
	opts.OnClose = func(s GoCacheProgStats) { st = s; calls++ }
	if err := RunGoCacheProg(context.Background(), opts, &in, &out); err != nil || calls != 1 {
		t.Fatalf("%v, OnClose called %d times", err, calls)
	}
	for _, r := range decodeResponses(t, &out)[1:] {
		if r.Err != "" || r.ID != 9999 && r.DiskPath == "" {
			t.Fatalf("%+v", r)
		}
	}
	return st
}

func TestGoCacheProgUploadsWithOneRequest(t *testing.T) {
	_, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	mux := http.NewServeMux()
	svc.Register(mux)
	var bodies []int64
	var before func(r *http.Request)
	rec := &recorder{next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			before(r)
		}
		bodies = append(bodies, r.ContentLength)
		mux.ServeHTTP(w, r)
	})}
	ts := httptest.NewServer(rec)
	defer ts.Close()

	a0, a1 := strings.Repeat("0000", 16), strings.Repeat("0001", 16)
	st := progPut(t, GoCacheProgOpts{Server: ts.URL, Workers: 1}, "same output", "same output", "")
	if got := strings.Count(rec.take(), "PUT /go/cache/action/"); got != 3 || len(bodies) != 3 || bodies[0] != 11 || bodies[1] != 0 {
		t.Errorf("want one request per action, the known output not sent again: %d requests, bodies %v", got, bodies)
	}
	if want := (GoCacheProgStats{Uploaded: 3, BytesUp: 11}); st != want {
		t.Errorf("%+v, want %+v", st, want)
	}

	// the output is evicted before the second action refers to it
	bodies = nil
	before = func(*http.Request) {
		if len(bodies) == 1 {
			os.RemoveAll(filepath.Join(svc.Store.Dir, "p1"))
		}
	}
	st = progPut(t, GoCacheProgOpts{Server: ts.URL, Workers: 1}, "same output", "same output")
	if got := rec.take(); got != "PUT /go/cache/action/"+a0+"\nPUT /go/cache/action/"+a1+"\nPUT /go/cache/action/"+a1 || st.Uploaded != 2 || st.Dropped != 0 {
		t.Errorf("%+v\n%s", st, got)
	}
	resp, b := do(t, "GET", ts.URL+"/go/cache/action/"+a1, map[string]string{"JOB-TOKEN": "tA"}, nil)
	if resp.StatusCode != 200 || string(b) != "same output" {
		t.Errorf("%d %q", resp.StatusCode, b)
	}
}

func TestGoCacheProgUploadsToAServerWithoutTheActionPut(t *testing.T) {
	_, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	for name, getAction := range map[string]bool{"404": false, "405": true} {
		old := http.NewServeMux()
		svc.route(old, "/go/cache/{key}", GoProto, octetStream, func(r *http.Request) string { return r.PathValue("key") })
		if getAction {
			old.HandleFunc("GET /go/cache/action/{aid}", svc.goAction)
		}
		rec := &recorder{next: old}
		ts := httptest.NewServer(rec)
		st := progPut(t, GoCacheProgOpts{Server: ts.URL, Workers: 1}, "one "+name, "two "+name)
		got := rec.take()
		ts.Close()
		if st.Uploaded != 2 || st.Dropped != 0 || strings.Count(got, "/action/") != 1 || strings.Count(got, "PUT ") != 5 {
			t.Errorf("%s: %+v\n%s", name, st, got)
		}
	}
	if st := svc.Store.Stats(); st[0].Entries != 6 { // two actions, which the second round replaced, and four outputs
		t.Errorf("%+v", st)
	}
}

// A large build puts faster than the uploads go out.
func TestGoCacheProgQueuesALargeBuild(t *testing.T) {
	const n = 1500
	outputs := make([]string, n)
	for i := range outputs {
		outputs[i] = fmt.Sprintf("output %d", i)
	}
	gate := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		w.WriteHeader(http.StatusCreated)
	}))
	defer ts.Close()
	time.AfterFunc(time.Second, func() { close(gate) })
	if st := progPut(t, GoCacheProgOpts{Server: ts.URL}, outputs...); st.Uploaded != n || st.Dropped != 0 {
		t.Errorf("%+v", st)
	}
}

func TestGoCacheProgCountsWhatItDidNotUpload(t *testing.T) {
	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-stop }))
	defer ts.Close()
	defer close(stop)
	start := time.Now()
	st := progPut(t, GoCacheProgOpts{Server: ts.URL, Workers: 2, DrainWait: 100 * time.Millisecond}, "a", "b", "c", "d", "e")
	if st.Uploaded != 0 || st.Dropped != 5 || time.Since(start) > 5*time.Second {
		t.Errorf("%+v after %v", st, time.Since(start))
	}
}

func TestGoCacheProgStats(t *testing.T) {
	_, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	mux := http.NewServeMux()
	svc.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	putAction(t, svc.Store, "p1", goActionMeta{OutputID: hex.EncodeToString(actOID), Size: 6}, []byte("output"))
	dir := t.TempDir()
	run := func(ids ...[]byte) (st GoCacheProgStats) {
		var in, out bytes.Buffer
		for i, id := range ids {
			_ = json.NewEncoder(&in).Encode(progRequest{ID: int64(i), Command: "get", ActionID: id})
		}
		// no close: the totals come at the end of the input too
		if err := RunGoCacheProg(context.Background(), GoCacheProgOpts{Dir: dir, Server: ts.URL, Token: "tA", OnClose: func(s GoCacheProgStats) { st = s }}, &in, &out); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := run(actAID, []byte("no such action")); st != (GoCacheProgStats{L2Hits: 1, Misses: 1, BytesDown: 6}) {
		t.Errorf("%+v", st)
	}
	if st := run(actAID); st != (GoCacheProgStats{L1Hits: 1}) {
		t.Errorf("%+v", st)
	}

	for want, st := range map[string]GoCacheProgStats{
		"silo gocacheprog: 420 local hits, 180 remote hits, 12 misses, 12 uploaded (1.4 MiB)":                      {L1Hits: 420, L2Hits: 180, Misses: 12, Uploaded: 12, BytesUp: 1468006},
		"silo gocacheprog: 0 local hits, 1 remote hits, 0 misses, 0 uploaded (0 B), 2.0 KiB downloaded, 3 dropped": {L2Hits: 1, BytesDown: 2048, Dropped: 3},
	} {
		if got := st.String(); got != want {
			t.Errorf("%s\nwant %s", got, want)
		}
	}
}

func TestStoreProjectStats(t *testing.T) {
	s := NewStore(t.TempDir(), 100)
	k1, k2 := strings.Repeat("aa", 8), strings.Repeat("bb", 8)
	put := func(ns, proto, key, body string) {
		_ = s.Put(ns, proto, key, strings.NewReader(body), int64(len(body)))
	}
	open := func(nss []string, proto, key string) {
		if f, _, err := s.OpenFirst(nss, proto, key); err == nil {
			f.Close()
		}
	}
	put("p1", "go", k1, "12345")
	if st := s.ProjectStats(); len(st) != 1 || st[0] != (ProjectStats{Namespace: "p1", Proto: "go", Puts: 1, Entries: 1, Bytes: 5}) {
		t.Fatalf("from the walk: %+v", st)
	}
	put("p1", "go", k1, "123") // replaced, after the walk
	put("p1_branch", "go", k2, "1234")
	put("p2", "turbo", k1, "1")
	put("p2", "turbo", k2, strings.Repeat("x", 101))
	branch := []string{"p1_branch", "p1"}
	open(branch, "go", k1) // from the default branch's: the branch's hit all the same
	open(branch, "go", k2)
	open(branch, "go", "cc"+k1)
	open([]string{"p1"}, "go", k1)
	s.Miss("go")
	want := []ProjectStats{
		{Namespace: "p1", Proto: "go", Hits: 1, Puts: 2, Entries: 1, Bytes: 3},
		{Namespace: "p1_branch", Proto: "go", Hits: 2, Misses: 1, Puts: 1, Entries: 1, Bytes: 4},
		{Namespace: "p2", Proto: "turbo", Puts: 1, Rejected: 1, Entries: 1, Bytes: 1},
	}
	if got := s.ProjectStats(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%+v\nwant %+v", got, want)
	}
	// and the totals per protocol are their sum
	if st := s.Stats(); len(st) != 2 || st[0] != (ProtoStats{Proto: "go", Hits: 3, Misses: 2, Puts: 3, Entries: 2, Bytes: 7}) {
		t.Errorf("%+v", st)
	}
}
