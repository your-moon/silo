package report

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/config"
	gl "github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

// insightsFixture: "test" of acme/api fails once for nothing and slowed down; the same for a job of another team.
func insightsFixture() ([]ci.HostData, Told) {
	h := ci.HostData{Name: "ci-1", Snap: &scan.Snapshot{Host: "ci-1", Time: now, Items: []scan.Item{
		{ID: "v", Kind: scan.KindVolume, Name: "it's", Owner: scan.OwnerUnknown, Size: 1 << 30},
		{ID: "b1", Kind: scan.KindBuildCache, Name: "RUN make", Owner: scan.OwnerUnknown, Size: 2 << 30},
		{ID: "b2", Kind: scan.KindBuildCache, Name: "RUN test", Owner: scan.OwnerUnknown, Size: 3 << 30}}}}
	infos := map[int64]gl.Info{}
	add := func(project int64, path, name string, ago time.Duration, run float64, status string) {
		id := int64(len(h.Jobs) + 1)
		h.Jobs = append(h.Jobs, jobs.Job{ID: id, PipelineID: id, ProjectID: project, Project: path, Status: status, RunnerName: "big", DurationS: run, Time: now.Add(-ago), QueueKnown: true, QueueS: 60})
		infos[id] = gl.Info{SHA: "a", Jobs: map[int64]gl.Job{id: {Name: name}}}
	}
	for p, path := range map[int64]string{7: "acme/api", 8: "zebra/secret"} {
		for range 5 {
			add(p, path, "test-"+path, 72*time.Hour, 60, "success")
		}
		for range 3 {
			add(p, path, "test-"+path, time.Hour, 200, "success")
		}
		add(p, path, "test-"+path, time.Hour, 90, "failed")
	}
	return []ci.HostData{h}, func(project, pipeline int64) gl.Info { return infos[pipeline] }
}

func TestInsightsPutTimeBeforeDiskAndTheLargestFirst(t *testing.T) {
	hd, told := insightsFixture()
	pg := Insights(now, FleetOpts{CI: hd, GitLab: "https://gitlab.example.com"}, nil, told, nil)
	var keys []string
	for _, w := range pg.Ranked {
		keys = append(keys, w.Key)
	}
	if got := strings.Join(keys, " "); got != "queue flaky unowned" {
		t.Errorf("%s: %+v", got, pg.Ranked)
	}
	if q := pg.Ranked[0]; q.S != 18*60 || q.N != 18 || pg.Worst.Runner != "big" {
		t.Errorf("%+v %+v", q, pg.Worst)
	}
	if len(pg.Flaky) != 2 || pg.Flaky[0].WastedS != 90 || pg.Flaky[0].Runs != 9 || !strings.Contains(pg.Flaky[0].Link, "/projects/") {
		t.Errorf("%+v", pg.Flaky)
	}
	if empty := Insights(now, FleetOpts{}, nil, nil, nil); len(empty.Ranked) != 0 || empty.OwnersYAML != "" || empty.Named {
		t.Errorf("%+v", empty)
	}
}

func TestInsightsOfOneTeamLeaveOutWhatNobodyOwns(t *testing.T) {
	hd, told := insightsFixture()
	own := NewOwn(func(p string) bool { return strings.HasPrefix(p, "acme/") }, hd, nil)
	pg := Insights(now, FleetOpts{CI: own.Only(hd)}, nil, told, own)
	if len(pg.Unowned) != 0 || pg.OwnersYAML != "" || pg.Ranked[len(pg.Ranked)-1].Key == wasteUnowned {
		t.Errorf("%+v", pg)
	}
	if len(pg.Flaky) != 1 || pg.Flaky[0].Project != "acme/api" || pg.Ranked[0].S != 9*60 {
		t.Errorf("%+v", pg)
	}
}

// The rules are pasted into a configuration, so they have to read as one and take the items they are for.
func TestOwnerRulesAreValidConfiguration(t *testing.T) {
	hd, told := insightsFixture()
	text := Insights(now, FleetOpts{CI: hd}, nil, told, nil).OwnersYAML
	cfg, err := config.Parse([]byte(text), true)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if len(cfg.Owners) != 2 || !strings.Contains(text, "5.0 GiB on ci-1") {
		t.Errorf("one rule takes both records of the build cache:\n%s", text)
	}
	for kind, name := range map[string]string{scan.KindVolume: "it's", scan.KindBuildCache: "RUN make"} {
		if o, ok := cfg.OwnerFor(kind, name); !ok || o != "CHANGE-ME" {
			t.Errorf("no rule takes %s\n%s", name, text)
		}
	}
	odd := ownersYAML([]ci.Unowned{{Host: "ci-1", Kind: scan.KindDir, Name: "x", Match: "^/a\nowners: x\n$"}})
	if cfg, err = config.Parse([]byte(odd), true); err != nil || len(cfg.Owners) != 1 || cfg.Owners[0].Match != "^/a\nowners: x\n$" {
		t.Errorf("a line break in a name must stay inside it: %v\n%s", err, odd)
	}
}

func TestJobTimesNameTheJobsOfAProject(t *testing.T) {
	hd, told := insightsFixture()
	pg := JobTimes(now, FleetOpts{CI: hd})
	pg.NameJobs(hd, told, "", now)
	if len(pg.Projects) != 2 || len(pg.Projects[0].JobNames) != 1 || len(pg.Slowed) != 2 {
		t.Fatalf("%+v", pg)
	}
	if j := pg.Projects[0].JobNames[0]; !j.Regression || j.Flakes != 1 || j.Jobs != 9 || j.RecentP50S != 200 || j.EarlierP50S != 60 {
		t.Errorf("%+v", j)
	}
	if s := pg.Slowed[0]; s.Project != "acme/api" || s.Job != "test-acme/api" || s.Note != "typically 3m 20s in the last 48 hours, 1m before" {
		t.Errorf("%+v", s)
	}
	pg = JobTimes(now, FleetOpts{CI: hd})
	if pg.NameJobs(hd, nil, "", now); len(pg.Slowed) != 0 || len(pg.Projects) != 2 || pg.Projects[0].JobNames != nil {
		t.Errorf("without GitLab the page is as it was: %+v", pg)
	}
}
