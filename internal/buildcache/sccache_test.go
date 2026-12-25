package buildcache

import (
	"encoding/xml"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSccacheAdapter(t *testing.T) {
	h := strings.Repeat("abc123", 10)
	for name, auth := range map[string]func(string) map[string]string{"basic": basic, "bearer": bearer, "job token": jobTok} {
		t.Run(name, func(t *testing.T) {
			testAdapter(t, adapterCase{path: "/sccache/a/b/c/" + h, proto: "sccache", key: "a_b_c_" + h, auth: auth})
		})
	}
}

func TestSccacheKey(t *testing.T) {
	for path, want := range map[string]string{"a/b/abcdef1234": "a_b_abcdef1234", "a//b/./c1": "a_b_c1", ".sccache_check": "dot.sccache_check",
		"": "", "a/b/": "", "../etc": "", "a/../../b": "", "a/..": ""} {
		got := sccacheKey(path)
		if got != want || got != "" && !ValidKey(got) {
			t.Errorf("%q -> %q, want %q", path, got, want)
		}
	}
	for _, bad := range []string{"a/b c", "a/b\x00", "a\\b", "_x/y", strings.Repeat("a/", 100) + "b"} {
		if ValidKey(sccacheKey(bad)) {
			t.Errorf("%q accepted as %q", bad, sccacheKey(bad))
		}
	}
}

// TestSccacheClientSequence sends what sccache's WebDAV client (opendal) sends: at the start a read and a write
// of .sccache_check, and before every write a PROPFIND of the parent directory, whose answer it parses.
func TestSccacheClientSequence(t *testing.T) {
	ts, _ := newCacheServer(t, map[string]fakeJob{"main": {ID: 5}}, 4096)
	base := ts.URL + "/sccache/"
	auth := basic("main")

	if resp, _ := do(t, "GET", base+".sccache_check", auth, nil); resp.StatusCode != 404 {
		t.Fatalf("check read: %d, anything but 200 and 404 stops sccache", resp.StatusCode)
	}
	type prop struct {
		Modified   string    `xml:"propstat>prop>getlastmodified"`
		Collection *struct{} `xml:"propstat>prop>resourcetype>collection"`
		Length     string    `xml:"propstat>prop>getcontentlength"`
		Status     string    `xml:"propstat>status"`
		Href       string    `xml:"href"`
	}
	propfind := func(path string) (int, prop) {
		t.Helper()
		h := basic("main")
		h["Depth"] = "0"
		resp, b := do(t, "PROPFIND", base+path, h, []byte(`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`))
		var ms struct {
			Response []prop `xml:"response"`
		}
		if resp.StatusCode != http.StatusMultiStatus {
			return resp.StatusCode, prop{}
		}
		if err := xml.Unmarshal(b, &ms); err != nil || len(ms.Response) != 1 {
			t.Fatalf("%v\n%s", err, b)
		}
		return resp.StatusCode, ms.Response[0]
	}
	for _, dir := range []string{"", "a/", "a/b/c/"} {
		c, p := propfind(dir)
		if c != 207 || p.Collection == nil || p.Status != "HTTP/1.1 200 OK" || p.Href != "/sccache/"+dir {
			t.Errorf("PROPFIND %q: %d %+v", dir, c, p)
		}
		if _, err := time.Parse(time.RFC1123, p.Modified); err != nil {
			t.Error(err)
		}
	}
	if resp, _ := do(t, "PUT", base+".sccache_check", auth, []byte("Hello, World!")); resp.StatusCode != 201 {
		t.Fatalf("check write: %d, sccache would only read", resp.StatusCode)
	}
	if c, _ := propfind("a/b/c/abc"); c != 404 {
		t.Errorf("PROPFIND of no entry: %d", c)
	}
	if c, p := propfind(".sccache_check"); c != 207 || p.Collection != nil || p.Length != "13" {
		t.Errorf("PROPFIND of an entry: %d %+v", c, p)
	}
	for _, dir := range []string{"", "a/", "a/b/c/"} {
		if resp, _ := do(t, "MKCOL", base+dir, auth, nil); resp.StatusCode != 201 {
			t.Errorf("MKCOL %q: %d", dir, resp.StatusCode)
		}
	}
	for _, m := range []string{"MKCOL", "PROPFIND"} {
		if resp, _ := do(t, m, base+"a/", basic("bad"), nil); resp.StatusCode != 401 {
			t.Errorf("%s with a bad token: %d", m, resp.StatusCode)
		}
		if resp, _ := do(t, m, base+"a%2F..%2F..%2Fb/", auth, nil); resp.StatusCode != 400 {
			t.Errorf("%s with ..: %d", m, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "PUT", base+"a%2F..%2Fb", auth, []byte("x")); resp.StatusCode != 400 {
		t.Errorf("PUT with ..: %d", resp.StatusCode)
	}
}
