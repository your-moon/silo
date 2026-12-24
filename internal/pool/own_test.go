package pool

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/scan"
)

// With ui_projects nothing of another project is named anywhere, though its jobs still hold slots and a place in line.
func TestNoUIAnswerNamesAnotherTeamsProject(t *testing.T) {
	srv, ts := newServer(t)
	at := func(min int) time.Time { return now.Add(time.Duration(min) * time.Minute) }
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/api/v4/projects":
			w.Write([]byte(`[{"id":1,"path_with_namespace":"zebra/secretive"},{"id":2,"path_with_namespace":"acme/api"}]`))
		case p == "/api/graphql":
			var q struct{ Variables map[string]string }
			json.NewDecoder(r.Body).Decode(&q)
			id, pl, name, since := "31", "61", "unit-tests", "2026-01-02T00:00:00Z"
			if q.Variables["p"] == "zebra/secretive" {
				id, pl, name, since = "30", "60", "secretive-job", "2026-01-01T00:00:00Z"
			}
			w.Write([]byte(`{"data":{"project":{"jobs":{"nodes":[{"id":"gid://gitlab/Ci::Build/` + id + `","name":"` + name + `","tags":["docker"],"queuedAt":"` + since +
				`","pipeline":{"id":"gid://gitlab/Ci::Pipeline/` + pl + `","ref":"main"}}]}}}}`))
		case strings.HasPrefix(p, "/api/v4/projects/1/pipelines/") && strings.HasSuffix(p, "/jobs"):
			w.Write([]byte(`[{"id":1,"name":"secretive-job","tag_list":["docker"],"commit":{"title":"Secretive title"}},{"id":3,"name":"secretive-job","tag_list":["docker"]}]`))
		case strings.HasPrefix(p, "/api/v4/projects/1/pipelines/"):
			w.Write([]byte(`{"status":"running","ref":"secretive-branch","sha":"abc","user":{"name":"Sam Secretive"}}`))
		case p == "/api/v4/projects/2/pipelines/50/jobs":
			w.Write([]byte(`[{"id":2,"name":"unit-tests","tag_list":["docker"]}]`))
		case p == "/api/v4/projects/2/pipelines/50":
			w.Write([]byte(`{"status":"success","ref":"main","sha":"def"}`))
		case strings.HasSuffix(p, "/merge_requests"):
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer gl.Close()
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\nui_projects: [ACME]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := func(id, pipeline, project int64, path string, end int) jobs.Job {
		return jobs.Job{ID: id, PipelineID: pipeline, ProjectID: project, Project: path, Status: "success", RunnerName: "big", Runner: "r1", DurationS: 600,
			QueueKnown: true, QueueS: 500, QueueSize: 3, Slots: 1, Time: at(end)}
	}
	// The other team's job 1 held the only slot while job 2 of the team waited, and its job 3 runs now.
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Jobs = []jobs.Job{job(1, 40, 1, "zebra/secretive", -20), job(2, 50, 2, "acme/api", -10)}
		s.Items = []scan.Item{
			{ID: "v", Name: "runner-x-project-1-concurrent-0-cache", Kind: scan.KindVolume, Owner: "zebra/secretive", Size: 3 << 30, Mount: "/", Dangling: true},
			{ID: "i", Name: "registry.example.com/zebra/secretive:1", Kind: scan.KindImage, Owner: "ci-shared", Size: 1 << 30, Mount: "/", Ref: "registry.example.com/zebra/secretive:1"},
			{ID: "d", Name: "runner-builds/r1", Kind: scan.KindDir, Owner: "ci-shared", Size: 2 << 30, Mount: "/", Path: "/home/runner/builds/r1",
				Checkouts: []scan.Checkout{{Path: "0/zebra/secretive", Size: 1 << 30}, {Path: "0/acme/api", Size: 1 << 30}}},
		}
		s.Warns = []string{"could not read zebra/secretive"}
		s.LastApply = &scan.LastApply{Time: at(-30), Done: 1, Actions: []string{"removed volume secretive-volume"}}
		s.DB = &scan.DBStatus{Time: at(-1), Running: true, Projects: []scan.DBProject{{Project: "zebra/secretive", Hits: 1}},
			Leases: []scan.DBLease{{Name: "secretive-lease", Project: "zebra/secretive", Holder: "secretive-holder"}}}
	}))
	msg, _ := json.Marshal(pulse.Message{Host: "ci-1", Live: pulse.Live{Time: now, Running: []jobs.Taken{{ID: 3, PipelineID: 60, ProjectID: 1, Project: "zebra/secretive", RunnerName: "big", Time: at(-2), Slots: 1}}}})
	req, _ := http.NewRequest("POST", ts.URL+"/api/v1/pulse", bytes.NewReader(msg))
	req.Header.Set("Authorization", "Bearer s3cret")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 204 {
		t.Fatal(err)
	}
	os.Chtimes(filepath.Join(srv.Data, "ci-1", pulse.LiveFile), now, now)
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := srv.GitLab.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.gen.Add(1)

	all := ""
	for _, path := range []string{"nav", "pipelines", "pipelines?q=secretive", "pipelines?open=40", "pipelines?open=60", "pipelines/50", "servers", "servers?hours=168", "servers?host=ci-1",
		"queue", "jobs", "hosts", "hosts/ci-1", "caches", "waiting"} {
		code, body := get(t, ts, "/api/v1/ui/"+path)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		low := strings.ToLower(body)
		if i := strings.Index(low, "secretive"); i >= 0 {
			t.Errorf("%s names another team's project: …%s…", path, body[max(0, i-150):min(len(body), i+60)])
		}
		if strings.Contains(low, "zebra") || strings.Contains(body, `"PipelineID":60`) || strings.Contains(body, `"PipelineID":40`) || strings.Contains(body, "project-1") {
			t.Errorf("%s points at another team's project: %.600s", path, body)
		}
		all += path + " " + body
	}
	for _, id := range []string{"40", "60"} {
		if code, _ := get(t, ts, "/api/v1/ui/pipelines/"+id); code != 404 {
			t.Errorf("pipeline %s: %d", id, code)
		}
	}
	has := func(path, want string) {
		t.Helper()
		if _, body := get(t, ts, "/api/v1/ui/"+path); !strings.Contains(body, want) {
			t.Errorf("%s lacks %s: %.900s", path, want, body)
		}
	}
	has("nav", `"Limited":true`)
	has("servers", `"Project":"another team's job"`) // the slot still shows as taken
	has("servers", `"ID":-`)
	has("pipelines/50", `"Project":"another team's job"`)                                            // and as what was waited for
	has("waiting", `"Waiting":1,"Stuck":0,"Partial":false,"Capped":false,"Limited":true,"Others":1`) // only the team's job is counted
	has("waiting", `"Ahead":1`)                                                                      // behind the other team's older one
	has("hosts/ci-1", `another team's data`)
	has("pipelines", `"Name":"unit-tests"`)

	// Without the list everything is named, as before.
	if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	has("waiting", `"Waiting":2`)
	has("servers", `"Project":"zebra/secretive"`)
	has("pipelines", `zebra/secretive`)
}
