package pool

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

// Every address of the app serves the page, so a link into it can be opened, reloaded and shared.
func TestAppPagesAndAssets(t *testing.T) {
	_, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, nil))
	var page string
	for path, want := range map[string]int{"/": 200, "/?open=5": 200, "/queue": 200, "/jobs": 200, "/hosts": 200, "/hosts?group=ci": 200, "/caches": 200, "/hosts/ci-1": 200, "/hosts/nope": 404, "/nope": 404, "/assets/": 404, "/assets/nope.js": 404} {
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
		Pipelines       []struct {
			ID    int64
			WaitS float64
			Why   string
			Jobs  []struct{ Q, S, E float64 }
		}
	}
	ask := func(q string) {
		t.Helper()
		code, body := get(t, ts, "/api/v1/ui/pipelines"+q)
		pg.Pipelines = nil
		if err := json.Unmarshal([]byte(body), &pg); code != 200 || err != nil {
			t.Fatalf("%d %v", code, err)
		}
	}
	ask("")
	if pg.Total != 2 || pg.Pipelines[0].ID != 51 {
		t.Fatalf("newest first: %+v", pg)
	}
	ask("?sort=waited")
	if p := pg.Pipelines[0]; p.ID != 50 || p.WaitS != 300 || p.Why != "Waited 5m of 6m for big" || p.Jobs[0].S != 300 || p.Jobs[0].E != 360 {
		t.Fatalf("%+v", p)
	}
	for _, q := range []string{"?q=API", "?q=50", "?q=%2350", "?q=1"} { // project, pipeline id, #id, job id
		if ask(q); pg.Matching != 1 || pg.Pipelines[0].ID != 50 {
			t.Errorf("%s: %+v", q, pg)
		}
	}
	if ask("?q=web&open=50"); len(pg.Pipelines) != 2 || pg.Matching != 1 {
		t.Errorf("a shared link must show the pipeline it names: %+v", pg)
	}
	// Pipeline 50 was queued 16 to 11 minutes ago and ran until 10 ago; 51 ran 5 minutes ago.
	hour := func(minAgo int) string {
		return strconv.FormatInt(now.Add(-time.Duration(minAgo)*time.Minute-time.Hour).Unix(), 10)
	}
	if ask("?hour=" + hour(8)); pg.Matching != 1 || pg.Pipelines[0].ID != 50 {
		t.Errorf("the hour that ended 8 minutes ago held only pipeline 50: %+v", pg)
	}
	if ask("?hour=" + hour(17)); pg.Matching != 0 {
		t.Errorf("nothing was queued or running yet: %+v", pg)
	}
	if _, body := get(t, ts, "/api/v1/ui/queue"); !strings.Contains(body, `"Runner":"big","Host":"ci-1","Jobs":2,"Known":2`) || !strings.Contains(body, `"TotalS":300`) {
		t.Errorf("queue: %.500s", body)
	}
}
