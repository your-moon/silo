package pool

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The pool server wires the memo routes to gitlab_url of fleet.yaml and shows the savings on the page.
func TestMemoRoutesUseFleetGitlabURL(t *testing.T) {
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("JOB-TOKEN") != "tok" {
			http.Error(w, "no", 401)
			return
		}
		switch r.URL.Path {
		case "/api/v4/job":
			json.NewEncoder(w).Encode(map[string]any{"status": "running", "pipeline": map[string]any{"project_id": 5}})
		case "/api/v4/projects/5":
			json.NewEncoder(w).Encode(map[string]any{"path_with_namespace": "grp/app"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gl.Close()
	s, ts := newServer(t)
	key := strings.Repeat("c", 64)
	do := func(method, body string) int {
		req, _ := http.NewRequest(method, ts.URL+"/api/v1/memo/"+key, strings.NewReader(body))
		req.Header.Set("JOB-TOKEN", "tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// No fleet.yaml: nothing can be verified, so a read misses and a write is refused.
	if c := do("GET", ""); c != 404 {
		t.Errorf("no gitlab_url, read %d", c)
	}
	if c := do("POST", `{"name":"x","duration_s":60}`); c != 503 {
		t.Errorf("no gitlab_url, write %d", c)
	}
	fp := filepath.Join(t.TempDir(), "fleet.yaml")
	os.WriteFile(fp, []byte("gitlab_url: "+gl.URL+"/\ndefaults: {mode: observe}\n"), 0o644)
	s.FleetPath = fp
	if c := do("POST", `{"name":"x","project_id":5,"duration_s":60}`); c != 201 {
		t.Fatalf("write %d", c)
	}
	if c := do("GET", ""); c != 200 {
		t.Fatalf("read %d", c)
	}
	_, page := get(t, ts, "/api/v1/ui/jobs")
	for _, want := range []string{`"Project":"grp/app","Hits":1`, `"Minutes":"1.0"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}
