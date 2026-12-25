package buildcache

import (
	"strings"
	"testing"
)

type adapterCase struct {
	name, path string
	proto, key string // where the entry must be in the store
	auth       func(string) map[string]string
	extra      map[string]string // headers the tool adds to a PUT
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }
func jobTok(tok string) map[string]string { return map[string]string{"JOB-TOKEN": tok} }
func basic(tok string) map[string]string {
	r := newReq()
	r.SetBasicAuth("anyone", tok)
	return map[string]string{"Authorization": r.Header.Get("Authorization")}
}

// testAdapter checks what every adapter promises: a round trip under the verified project, reads that fail open,
// writes that fail loudly, and branches that can read the default branch's entries but not replace them.
func testAdapter(t *testing.T, tc adapterCase) {
	ts, svc := newCacheServer(t, map[string]fakeJob{
		"main":  {ID: 5, Ref: "main", DefaultBranch: "main", Source: "push"},
		"mr":    {ID: 5, Ref: "x", DefaultBranch: "main", Source: "merge_request_event"},
		"other": {ID: 6, Ref: "main", DefaultBranch: "main", Source: "push"},
	}, 4096)
	url := ts.URL + tc.path
	send := func(method, tok, body string) (int, string) {
		t.Helper()
		h := tc.auth(tok)
		if method == "PUT" {
			for k, v := range tc.extra {
				h[k] = v
			}
		}
		resp, b := do(t, method, url, h, []byte(body))
		return resp.StatusCode, string(b)
	}
	want := func(what string, code, wantCode int) {
		t.Helper()
		if code != wantCode {
			t.Errorf("%s: %d, want %d", what, code, wantCode)
		}
	}
	c, _ := send("GET", "main", "")
	want("GET of nothing", c, 404)
	c, _ = send("HEAD", "main", "")
	want("HEAD of nothing", c, 404)
	c, _ = send("PUT", "main", "from main")
	want("PUT", c, 201)
	if n, err := svc.Store.Stat("p5", tc.proto, tc.key); err != nil || n != 9 {
		t.Errorf("not stored as p5/%s/%s: %v", tc.proto, tc.key, err)
	}
	if c, b := send("GET", "main", ""); c != 200 || b != "from main" {
		t.Errorf("GET: %d %q", c, b)
	}
	c, _ = send("HEAD", "main", "")
	want("HEAD", c, 200)
	c, _ = send("GET", "other", "")
	want("GET by another project", c, 404)
	c, _ = send("GET", "bad", "")
	want("GET with a bad token (fails open)", c, 404)
	c, _ = send("PUT", "bad", "x")
	want("PUT with a bad token", c, 401)
	c, _ = send("PUT", "main", strings.Repeat("x", 4097))
	want("PUT over the cap", c, 413)

	if c, b := send("GET", "mr", ""); c != 200 || b != "from main" {
		t.Errorf("a branch reads the default branch's entry: %d %q", c, b)
	}
	c, _ = send("PUT", "mr", "from mr")
	want("PUT by a branch", c, 201)
	if _, b := send("GET", "main", ""); b != "from main" {
		t.Errorf("a branch replaced the default branch's entry: %q", b)
	}
	if _, b := send("GET", "mr", ""); b != "from mr" {
		t.Errorf("a branch reads its own entry first: %q", b)
	}
}

func TestTurboAdapter(t *testing.T) {
	h := "0123456789abcdef"
	for name, auth := range map[string]func(string) map[string]string{"bearer": bearer, "job token": jobTok} {
		t.Run(name, func(t *testing.T) {
			testAdapter(t, adapterCase{path: "/v8/artifacts/" + h + "?slug=silo", proto: "turbo", key: h, auth: auth,
				extra: map[string]string{"x-artifact-tag": "c2ln", "x-artifact-duration": "1200"}})
		})
	}
	ts, _ := newCacheServer(t, map[string]fakeJob{"main": {ID: 5}}, 4096)
	resp, b := do(t, "GET", ts.URL+"/v8/artifacts/status", bearer("main"), nil)
	if resp.StatusCode != 200 || string(b) != `{"status":"enabled"}` || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("status: %d %s", resp.StatusCode, b)
	}
	do(t, "PUT", ts.URL+"/v8/artifacts/"+h, bearer("main"), []byte("x"))
	if resp, _ := do(t, "GET", ts.URL+"/v8/artifacts/"+h, bearer("main"), nil); resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("type %q", resp.Header.Get("Content-Type"))
	}
	if resp, _ := do(t, "PUT", ts.URL+"/v8/artifacts/.hidden", bearer("main"), []byte("x")); resp.StatusCode != 400 {
		t.Errorf("bad hash: %d", resp.StatusCode)
	}
}
