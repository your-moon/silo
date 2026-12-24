package pool

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/your-moon/silo/internal/config"
)

// build_cache in the serve config turns on /gradle/cache/<key> (job token as the Basic password, checked
// against fleet.yaml's gitlab_url) and a "Build cache" row per protocol on the page. Without it the route is absent.
func TestBuildCacheRoutesAndPage(t *testing.T) {
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("JOB-TOKEN") != "tok" {
			http.Error(w, "no", 401)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "running", "pipeline": map[string]any{"project_id": 5}, "path_with_namespace": "grp/app"})
	}))
	defer gl.Close()
	dir := filepath.Join(t.TempDir(), "bc")
	cfg, err := config.Parse([]byte("build_cache: {dir: "+dir+", max_entry: 1MiB}\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	s := New(t.TempDir(), "s3cret", cfg)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	fp := filepath.Join(t.TempDir(), "fleet.yaml")
	os.WriteFile(fp, []byte("gitlab_url: "+gl.URL+"\ndefaults: {mode: observe}\n"), 0o644)
	s.FleetPath = fp
	key := strings.Repeat("ab", 16)
	do := func(method, body string) (int, string) {
		req, _ := http.NewRequest(method, ts.URL+"/gradle/cache/"+key, strings.NewReader(body))
		req.SetBasicAuth("ci", "tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(strings.Builder)
		buf := make([]byte, 64)
		for {
			n, e := resp.Body.Read(buf)
			b.Write(buf[:n])
			if e != nil {
				break
			}
		}
		return resp.StatusCode, b.String()
	}
	if c, _ := do("GET", ""); c != 404 {
		t.Fatalf("miss: %d", c)
	}
	if c, _ := do("PUT", "blob"); c != 201 {
		t.Fatalf("put: %d", c)
	}
	if c, b := do("GET", ""); c != 200 || b != "blob" {
		t.Fatalf("get: %d %q", c, b)
	}
	_, page := get(t, ts, "/api/v1/ui/caches")
	for _, want := range []string{`"Proto":"gradle"`, "50%"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// off by default
	_, ts2 := newServer(t)
	resp, _ := http.Get(ts2.URL + "/gradle/cache/" + key)
	if resp.StatusCode != 404 {
		t.Fatalf("no build_cache configured: %d", resp.StatusCode)
	}
	_, page = get(t, ts2, "/api/v1/ui/caches")
	if !strings.Contains(page, `"BuildCache":null`) {
		t.Error("the section must not show without build_cache")
	}
}
