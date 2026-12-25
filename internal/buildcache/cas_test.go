package buildcache

import (
	"net/http"
	"strings"
	"testing"
)

func newReq() *http.Request {
	r, _ := http.NewRequest("GET", "http://x/", nil)
	return r
}

func TestCASAdapter(t *testing.T) {
	sum := strings.Repeat("0f", 32)
	for name, auth := range map[string]func(string) map[string]string{"basic": basic, "bearer": bearer, "job token": jobTok} {
		for _, kind := range []string{"cas", "ac"} {
			t.Run(kind+" "+name, func(t *testing.T) {
				testAdapter(t, adapterCase{path: "/" + kind + "/" + sum, proto: "cas", key: kind + "-" + sum, auth: auth})
			})
		}
	}
	// the same key is another entry under /cas/ than under /ac/
	ts, _ := newCacheServer(t, map[string]fakeJob{"main": {ID: 5}}, 4096)
	do(t, "PUT", ts.URL+"/cas/"+sum, basic("main"), []byte("blob"))
	if resp, _ := do(t, "GET", ts.URL+"/ac/"+sum, basic("main"), nil); resp.StatusCode != 404 {
		t.Errorf("ac answers with a cas entry: %d", resp.StatusCode)
	}
	for _, bad := range []string{"a%2Fb", "%2e%2e%2fx", strings.Repeat("a", 200)} {
		if resp, _ := do(t, "PUT", ts.URL+"/cas/"+bad, basic("main"), []byte("x")); resp.StatusCode != 400 {
			t.Errorf("key %q: %d", bad, resp.StatusCode)
		}
	}
}
