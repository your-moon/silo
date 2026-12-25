package pool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/scan"
)

// Every address of the app serves the page, so a link into it can be opened, reloaded and shared.
func TestAppPagesAndAssets(t *testing.T) {
	_, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, nil))
	var page string
	for path, want := range map[string]int{"/": 200, "/?open=5": 200, "/queue": 200, "/jobs": 200, "/insights": 200, "/hosts": 200, "/hosts?group=ci": 200, "/caches": 200, "/hosts/ci-1": 200, "/hosts/nope": 404, "/nope": 404, "/assets/": 404, "/assets/nope.js": 404} {
		code, body := get(t, ts, path)
		if code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
		if want == 200 {
			page = body
		}
	}
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("policy %q", csp)
	}
	// The committed build must be whole: what the page names has to be there, and nothing may come from elsewhere.
	names := regexp.MustCompile(`(?:src|href)="([^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(names) < 3 {
		t.Fatalf("the embedded page names no script, style and icon: run `bun run build` in web/\n%s", page)
	}
	for _, m := range names {
		if !strings.HasPrefix(m[1], "/assets/") {
			t.Errorf("the page loads %s", m[1])
			continue
		}
		if code, body := get(t, ts, m[1]); code != 200 || body == "" {
			t.Errorf("%s: %d", m[1], code)
		}
	}
}

type pipe struct {
	ID    int64
	WaitS float64
	Why   string
	Jobs  []struct{ Q, S, E float64 }
}

// From the snapshot a runner host pushes to what a developer reads: which runner the pipeline waited for.
func TestPipelinesAndQueueFromPushedJobs(t *testing.T) {
	_, ts := newServer(t)
	job := func(id, pipeline int64, project string, endMin, run, wait float64) jobs.Job {
		return jobs.Job{ID: id, PipelineID: pipeline, ProjectID: pipeline, Project: project, Status: "success", RunnerName: "big", DurationS: run,
			QueueKnown: true, QueueS: wait, Time: now.Add(-time.Duration(endMin * float64(time.Minute)))}
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Jobs = []jobs.Job{job(1, 50, "acme/api", 10, 60, 300), job(2, 51, "acme/web", 5, 30, 0)}
	}))
	var pg struct {
		Matching, Total int
		Changes         []struct {
			Pipelines []pipe
		}
	}
	var pipes []pipe
	ask := func(q string) {
		t.Helper()
		code, body := get(t, ts, "/api/v1/ui/pipelines"+q)
		pg.Changes, pipes = nil, nil
		if err := json.Unmarshal([]byte(body), &pg); code != 200 || err != nil {
			t.Fatalf("%d %v", code, err)
		}
		for _, c := range pg.Changes {
			pipes = append(pipes, c.Pipelines...)
		}
	}
	ask("")
	if pg.Total != 2 || pipes[0].ID != 51 {
		t.Fatalf("newest first: %+v", pg)
	}
	ask("?sort=waited")
	if p := pipes[0]; p.ID != 50 || p.WaitS != 300 || p.Why != "Waited 5m of 6m for big" || p.Jobs[0].S != 300 || p.Jobs[0].E != 360 {
		t.Fatalf("%+v", p)
	}
	for _, q := range []string{"?q=API", "?q=50", "?q=%2350", "?q=1"} { // project, pipeline id, #id, job id
		if ask(q); pg.Matching != 1 || pipes[0].ID != 50 {
			t.Errorf("%s: %+v", q, pg)
		}
	}
	if ask("?q=web&open=50"); len(pipes) != 2 || pg.Matching != 1 {
		t.Errorf("a shared link must show the pipeline it names: %+v", pg)
	}
	// Pipeline 50 was queued 16 to 11 minutes ago and ran until 10 ago; 51 ran 5 minutes ago.
	hour := func(minAgo int) string {
		return strconv.FormatInt(now.Add(-time.Duration(minAgo)*time.Minute-time.Hour).Unix(), 10)
	}
	if ask("?hour=" + hour(8)); pg.Matching != 1 || pipes[0].ID != 50 {
		t.Errorf("the hour that ended 8 minutes ago held only pipeline 50: %+v", pg)
	}
	if ask("?hour=" + hour(17)); pg.Matching != 0 {
		t.Errorf("nothing was queued or running yet: %+v", pg)
	}
	if _, body := get(t, ts, "/api/v1/ui/queue"); !strings.Contains(body, `"Runner":"big","Host":"ci-1","Jobs":2,"Known":2`) || !strings.Contains(body, `"TotalS":300`) {
		t.Errorf("queue: %.500s", body)
	}
}

// With a token the two pipelines of a merge request are one line under its title, found by branch and job name.
func TestPipelinesOfAMergeRequestAreOneChange(t *testing.T) {
	srv, ts := newServer(t)
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answers := map[string]string{
			"/api/v4/projects/7/pipelines/50":                          `{"source":"merge_request_event","ref":"refs/merge-requests/12/head","sha":"aaaaaaaa","status":"success"}`,
			"/api/v4/projects/8/pipelines/90":                          `{"source":"merge_request_event","ref":"refs/merge-requests/3/head","sha":"bbb","status":"success","user":{"name":"Ana Example"}}`,
			"/api/v4/projects/8/pipelines/90/jobs":                     `[{"id":9,"name":"build","commit":{"title":"wip"}}]`,
			"/api/v4/projects/8/merge_requests/3":                      `{"iid":3,"title":"Faster search","source_branch":"search"}`,
			"/api/v4/projects/7/pipelines/50/jobs":                     `[{"id":1,"name":"unit-tests"}]`,
			"/api/v4/projects/7/pipelines/51":                          `{"source":"push","ref":"main","sha":"mmm","status":"success"}`,
			"/api/v4/projects/7/pipelines/51/jobs":                     `[{"id":2,"name":"deploy"}]`,
			"/api/v4/projects/7/merge_requests/12":                     `{"iid":12,"title":"Login error on top","source_branch":"login-error"}`,
			"/api/v4/projects/7/repository/commits/mmm/merge_requests": `[{"iid":12,"title":"Login error on top","source_branch":"login-error"}]`,
		}
		if a := answers[r.URL.Path]; a != "" && r.Header.Get("PRIVATE-TOKEN") == "gl-s3cret" {
			w.Write([]byte(a))
			return
		}
		w.WriteHeader(404)
	}))
	defer gl.Close()
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := func(id, pipeline int64, endMin float64) jobs.Job {
		return jobs.Job{ID: id, PipelineID: pipeline, ProjectID: 7, Project: "acme/api", Status: "success", RunnerName: "big", DurationS: 60, QueueKnown: true, QueueS: 30,
			Time: now.Add(-time.Duration(endMin * float64(time.Minute)))}
	}
	other := job(9, 90, 6) // ended as the deploy job started
	other.ProjectID, other.Project = 8, "acme/web"
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) { s.Jobs = []jobs.Job{job(1, 50, 10), job(2, 51, 5), other} }))
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.gen.Add(1)
	for _, q := range []string{"?q=acme/api", "?q=login-error", "?q=!12", "?q=unit-tests", "?q=on+top"} {
		_, body := get(t, ts, "/api/v1/ui/pipelines"+q)
		if !strings.Contains(body, `"Matching":1,"Total":2,"Pipelines":3`) || !strings.Contains(body, `"Title":"Login error on top"`) || !strings.Contains(body, `"Name":"unit-tests"`) {
			t.Errorf("%q: %.900s", q, body)
		}
		if strings.Contains(body, "gl-s3cret") {
			t.Fatal("the token is on the page")
		}
	}
	if _, body := get(t, ts, "/api/v1/ui/pipelines/51"); !strings.Contains(body, `"Behind":[]`) || !strings.Contains(body, `"Ahead":[{"PipelineID":90,"Project":"acme/web","Title":"Faster search","By":"Ana Example","MR":3,"Jobs":1,"S":30}]`) {
		t.Errorf("who was ahead: %.1500s", body)
	}
	if _, body := get(t, ts, "/api/v1/ui/servers"); !strings.Contains(body, `"Name":"deploy"`) {
		t.Errorf("the slots name the jobs: %.900s", body)
	}
}

// From GitLab's answer to what the first page reads: the job that waits, by name.
func TestTheFirstPageNamesTheWaitingJobs(t *testing.T) {
	srv, ts := newServer(t)
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects":
			w.Write([]byte(`[{"id":7,"path_with_namespace":"acme/api"}]`))
		case "/api/graphql":
			w.Write([]byte(`{"data":{"project":{"jobs":{"nodes":[{"id":"gid://gitlab/Ci::Build/5","name":"unit-tests","stuck":true,"tags":["light"],` +
				`"queuedAt":"2026-01-01T00:00:00Z","pipeline":{"id":"gid://gitlab/Ci::Pipeline/60","ref":"main"}}]}}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer gl.Close()
	ask := func() string {
		code, body := get(t, ts, "/api/v1/ui/waiting")
		if code != 200 || strings.Contains(body, "gl-s3cret") {
			t.Fatalf("%d %s", code, body)
		}
		return body
	}
	if body := ask(); !strings.Contains(body, `"Known":false,"On":false`) {
		t.Errorf("without a token: %s", body)
	}
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	if err := srv.GitLab.QueueRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body := ask(); !strings.Contains(body, `"Known":true,"On":true`) || !strings.Contains(body, `"Waiting":0,"Stuck":1`) || !strings.Contains(body, `"Jobs":["unit-tests"]`) ||
		!strings.Contains(body, `"Link":"`+gl.URL+`/acme/api/-/pipelines/60","Known":false`) {
		t.Errorf("%s", body)
	}
}

// A project with a pipeline that still goes is asked about every round, so Silo has to name it.
func TestProjectsWithAPipelineStillGoingAreNamed(t *testing.T) {
	srv, ts := newServer(t)
	job := func(id, pipeline int64, project string) jobs.Taken {
		return jobs.Taken{ID: id, PipelineID: pipeline, ProjectID: pipeline, Project: project, RunnerName: "big", Time: now.Add(-time.Minute)}
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Jobs = []jobs.Job{{ID: 1, PipelineID: 8, ProjectID: 8, Project: "acme/done", Status: "success", RunnerName: "big", DurationS: 60, Time: now.Add(-time.Hour)}}
	}))
	req, _ := json.Marshal(pulse.Message{Host: "ci-1", Live: pulse.Live{Time: now, Running: []jobs.Taken{job(2, 9, "acme/going")}}})
	r, _ := http.NewRequest("POST", ts.URL+"/api/v1/pulse", bytes.NewReader(req))
	r.Header.Set("Authorization", "Bearer s3cret")
	resp, err := http.DefaultClient.Do(r)
	if err != nil || resp.StatusCode != 204 {
		t.Fatal(err, resp.Status)
	}
	os.Chtimes(filepath.Join(srv.Data, "ci-1", pulse.LiveFile), now, now)
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	if got := srv.GitLab.Open(); len(got) != 1 || got[0].ID != 9 || got[0].Path != "acme/going" {
		t.Errorf("%+v", got)
	}
}

// Job names and what CI wasted come from the same record, and with ui_projects only the team's own are in either.
func TestInsightsAndJobNamesFromPushedJobs(t *testing.T) {
	srv, ts := newServer(t)
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var project, pipeline int64
		rest := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/")
		if n, _ := fmt.Sscanf(rest, "%d/pipelines/%d", &project, &pipeline); n != 2 {
			w.WriteHeader(404)
			return
		}
		name := map[int64]string{1: "zebra-tests", 2: "unit-tests"}[project]
		if strings.HasSuffix(rest, "/jobs") {
			fmt.Fprintf(w, `[{"id":%d,"name":"%s"}]`, pipeline, name) // job n is the one of pipeline n
			return
		}
		fmt.Fprintf(w, `{"status":"success","ref":"main","sha":"sha-%d","source":"schedule"}`, project)
	}))
	defer gl.Close()
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	config := func(more string) {
		t.Helper()
		if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"+more), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config("")
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		id := int64(0)
		for project, path := range map[int64]string{1: "zebra/secretive", 2: "acme/api"} {
			for i := range 6 {
				id++
				j := jobs.Job{ID: id, PipelineID: id, ProjectID: project, Project: path, Status: "success", RunnerName: "big", DurationS: 30, QueueKnown: true, QueueS: 400,
					Time: now.Add(-time.Duration(i+1) * time.Hour)}
				if i == 5 {
					j.Status = "failed"
				}
				s.Jobs = append(s.Jobs, j)
				if i < 5 { // three days ago it took a third of the time
					id++
					j.ID, j.PipelineID, j.DurationS, j.Time = id, id, 10, j.Time.Add(-72*time.Hour)
					s.Jobs = append(s.Jobs, j)
				}
			}
		}
		s.Items = append(s.Items, scan.Item{ID: "m", Name: "mystery", Kind: scan.KindVolume, Owner: scan.OwnerUnknown, Size: 1 << 30, Mount: "/"})
	}))
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.gen.Add(1)
	ask := func(what string) string {
		t.Helper()
		code, body := get(t, ts, "/api/v1/ui/"+what)
		if code != 200 || strings.Contains(body, "gl-s3cret") {
			t.Fatalf("%s: %d %.600s", what, code, body)
		}
		return body
	}
	has := func(what string, wants ...string) {
		t.Helper()
		body := ask(what)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s: %.1500s", what, want, body)
			}
		}
	}
	has("jobs", `"Name":"unit-tests","Jobs":11,"Passed":10,"Failed":1,"Flakes":1`, `"Name":"zebra-tests"`, `"Job":"zebra-tests","Note":"typically 30s in the last 48 hours, 10s before"`)
	has("insights", `"Key":"queue","S":8800`, `"Key":"flaky","S":60`, `"Job":"unit-tests","Runner":"big","Host":"ci-1","Runs":10`, `"Job":"zebra-tests"`, `"Name":"mystery"`, `match: '^mystery$'`)

	config("ui_projects: [acme]\n")
	has("jobs", `"Name":"unit-tests"`, `"Job":"unit-tests","Note":"typically 30s`)
	has("insights", `"Key":"queue","S":4400`, `"Key":"flaky","S":30`, `"Job":"unit-tests"`)
	for _, what := range []string{"jobs", "insights"} {
		body := ask(what)
		for _, not := range []string{"zebra", "secretive", "mystery"} {
			if strings.Contains(body, not) {
				t.Errorf("%s names %s: %.1500s", what, not, body)
			}
		}
	}
}

// withJobs is a server with a host that ran jobs of two pipelines, and a GitLab whose name for them the test changes.
func withJobs(t testing.TB, n int) (srv *Server, name *atomic.Value) {
	t.Helper()
	name = &atomic.Value{}
	name.Store("unit-tests")
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jobs") {
			fmt.Fprintf(w, `[{"id":1,"name":"%s"},{"id":2,"name":"%s"}]`, name.Load(), name.Load())
			return
		}
		w.Write([]byte(`{"status":"running","ref":"main"}`))
	}))
	t.Cleanup(gl.Close)
	srv = New(t.TempDir(), "s3cret", nil)
	srv.Now = func() time.Time { return now }
	srv.FleetPath = filepath.Join(t.TempDir(), "fleet.yaml")
	if err := os.WriteFile(srv.FleetPath, []byte("gitlab_url: "+gl.URL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		for i := range n {
			s.Jobs = append(s.Jobs, jobs.Job{ID: int64(i + 1), PipelineID: int64(i/20 + 1), ProjectID: 2, Project: "acme/api", Status: "success", RunnerName: "big",
				DurationS: 30, QueueKnown: true, QueueS: 400, Time: now.Add(-time.Duration(i) * time.Minute)})
		}
	})
	r := httptest.NewRequest("POST", "/api/v1/snapshots", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer s3cret")
	w := httptest.NewRecorder()
	if srv.Handler().ServeHTTP(w, r); w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	srv.AskGitLab(func() (string, error) { return "gl-s3cret", nil })
	return srv, name
}

// The answers that take no question are encoded once per view, and a new view comes with a push, with news from GitLab
// and with the minute, not sooner.
func TestPagesAreEncodedOncePerView(t *testing.T) {
	srv, name := withJobs(t, 2)
	clock := now
	srv.Now = func() time.Time { return clock }
	h := srv.Handler()
	ask := func(what string) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/ui/"+what, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("%s: %d %v %.300s", what, w.Code, w.Header(), w.Body)
		}
		return w.Body.String()
	}
	pages := map[string]func(*fleetView) *uiPage{
		"jobs":     func(v *fleetView) *uiPage { return &v.jobsPage },
		"insights": func(v *fleetView) *uiPage { return &v.insightsPage },
		"queue":    func(v *fleetView) *uiPage { return &v.queuePage },
		"caches":   func(v *fleetView) *uiPage { return &v.cachesPage },
		"hosts":    func(v *fleetView) *uiPage { return &v.hostsPage },
	}
	// encoded asks for every page and returns where the bytes of each answer are kept.
	encoded := func() map[string]*byte {
		t.Helper()
		out := map[string]*byte{}
		for what, page := range pages {
			body := ask(what)
			kept := page(srv.current()).body
			if string(kept) != body {
				t.Fatalf("%s: the answer is not the one that is kept", what)
			}
			out[what] = &kept[0]
		}
		return out
	}
	was := encoded()
	compare := func(why string, same bool) {
		t.Helper()
		is := encoded()
		for what := range pages {
			if (is[what] == was[what]) != same {
				t.Errorf("%s: %s kept %v, want %v", why, what, !same, same)
			}
		}
		was = is
	}
	compare("asked again", true)
	clock = now.Add(59 * time.Second)
	compare("within the minute", true)
	srv.gen.Add(1)
	compare("a host reported", false)
	compare("asked again", true)

	hosts := srv.current().hosts
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body := ask("jobs"); !strings.Contains(body, `"Name":"unit-tests"`) {
		t.Errorf("GitLab named the jobs, the page does not: %.900s", body)
	}
	compare("GitLab said something", false)
	if srv.current().hosts[0] != hosts[0] {
		t.Error("news from GitLab changes nothing about a host")
	}
	clock = now.Add(time.Minute)
	compare("the next minute", false)
	if srv.current().hosts[0] == hosts[0] {
		t.Error("ages move with the clock")
	}

	name.Store("renamed-tests")
	clock = now.Add(2 * time.Minute) // time to ask about a running pipeline again
	was = encoded()
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"jobs", "insights"} {
		if body := ask(what); strings.Contains(body, "unit-tests") {
			t.Errorf("%s still has the old name: %.900s", what, body)
		}
	}
	compare("GitLab said something else", false)
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	compare("GitLab had nothing new", true)
}

func TestAPageIsBuiltOnceForACrowdAndAgainAfterAFailure(t *testing.T) {
	var p uiPage
	built := 0
	func() {
		defer func() { recover() }()
		p.get(0, func() any { panic("no") })
	}()
	if _, err := p.get(0, func() any { return func() {} }); err == nil {
		t.Error("a function cannot be encoded")
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, err := p.get(0, func() any { built++; return 7 }); err != nil || string(b) != "7\n" {
				t.Errorf("%q %v", b, err)
			}
		}()
	}
	wg.Wait()
	if built != 1 {
		t.Errorf("built %d times", built)
	}
	if b, _ := p.get(1, func() any { return 8 }); string(b) != "8\n" {
		t.Errorf("another revision: %q", b)
	}
}

type discard struct{ h http.Header }

func (d discard) Header() http.Header         { return d.h }
func (d discard) Write(b []byte) (int, error) { return len(b), nil }
func (d discard) WriteHeader(int)             {}

// "kept" is what every further request costs, "built" the first one after a host reported.
func BenchmarkUIPages(b *testing.B) {
	srv, _ := withJobs(b, 5000)
	h := srv.Handler()
	for _, what := range []string{"jobs", "insights", "queue", "caches", "hosts"} {
		req, w := httptest.NewRequest("GET", "/api/v1/ui/"+what, nil), discard{http.Header{}}
		b.Run(what+"/kept", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(w, req)
			}
		})
		b.Run(what+"/built", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				srv.gen.Add(1)
				h.ServeHTTP(w, req)
			}
		})
	}
}
