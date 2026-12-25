package ci

import (
	"testing"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
)

// ran is one run of a named job; every run has a pipeline of its own.
type ran struct {
	name, sha string
	ago       time.Duration
	run, wait float64
	status    string // empty: passed
	runner    string // empty: big
	source    string
}

// record makes the runs a host's jobs, and GitLab's answers about them. Job and pipeline n is the nth run, from 1.
func record(runs ...ran) (HostData, func(project, pipeline int64) gitlab.Info) {
	h, infos := HostData{Name: "ci-1"}, map[int64]gitlab.Info{}
	for i, r := range runs {
		id := int64(i + 1)
		j := jobs.Job{ID: id, PipelineID: id, ProjectID: 7, Project: "acme/api", Status: "success", RunnerName: "big", Time: now.Add(-r.ago), DurationS: r.run, QueueKnown: true, QueueS: r.wait}
		if r.runner != "" {
			j.RunnerName = r.runner
		}
		if r.status != "" {
			j.Status = r.status
		}
		h.Jobs = append(h.Jobs, j)
		infos[id] = gitlab.Info{SHA: r.sha, Source: r.source, Jobs: map[int64]gitlab.Job{id: {Name: r.name}}}
	}
	return h, func(project, pipeline int64) gitlab.Info { return infos[pipeline] }
}

func times(n int, r ran) []ran {
	var out []ran
	for range n {
		out = append(out, r)
	}
	return out
}

const day = 24 * time.Hour

func TestJobsOfAProjectAreToldApartByName(t *testing.T) {
	runs := append(times(4, ran{name: "lint", sha: "a", ago: time.Hour, run: 10}), times(4, ran{name: "test", sha: "a", ago: time.Hour, run: 480})...)
	runs = append(runs, ran{name: "test", sha: "b", ago: 8 * day, run: 9000}, ran{ago: time.Hour, run: 5}) // too old; no name
	h, told := record(runs...)
	got := JobNames(Named([]HostData{h}, told, now, Window), now)["acme/api"]
	if len(got) != 2 || got[0].Name != "test" || got[0].P50S != 480 || got[1].Name != "lint" || got[1].P50S != 10 || got[1].Jobs != 4 {
		t.Fatalf("the slowest first, each with its own time: %+v", got)
	}
	if got := JobNames(Named([]HostData{h}, nil, now, Window), now); len(got) != 0 {
		t.Errorf("without GitLab no job has a name: %+v", got)
	}
}

func TestAFlakeFailedAndPassedOnTheSameCommit(t *testing.T) {
	h, told := record(
		ran{name: "test", sha: "a", ago: 3 * time.Hour, run: 100, status: "failed"},
		ran{name: "test", sha: "a", ago: 2 * time.Hour, run: 110},
		ran{name: "test", sha: "b", ago: 2 * time.Hour, run: 50, status: "failed"}, // broke, and the next commit mended it
		ran{name: "test", sha: "c", ago: time.Hour, run: 110},
		ran{name: "lint", sha: "b", ago: time.Hour, run: 10}, // another job passed there
		ran{name: "test", sha: "c", ago: time.Hour, run: 30, status: "canceled"},
		ran{name: "test", ago: time.Hour, run: 1, status: "failed"}, ran{name: "test", ago: time.Hour, run: 1}, // no commit known
	)
	for _, r := range JobNames(Named([]HostData{h}, told, now, Window), now)["acme/api"] {
		if r.Name == "test" && (r.Flakes != 1 || r.Failed != 3 || r.Passed != 3 || r.Jobs != 7) {
			t.Errorf("%+v", r)
		}
	}
}

func TestAJobThatTakesLongerThanItDid(t *testing.T) {
	old, new := 3*day, time.Hour
	for name, c := range map[string]struct {
		earlier, recent int
		was, is         float64
		want            bool
	}{
		"slower":                       {5, 3, 60, 100, true},
		"exactly half as long again":   {5, 3, 30, 45, true},
		"many slow runs, few before":   {5, 40, 60, 100, true}, // the week's median is a slow run by now
		"too few recent runs":          {5, 2, 60, 100, false},
		"too few runs before":          {4, 3, 60, 100, false},
		"only a few seconds more":      {5, 3, 5, 19, false},
		"longer, but not by that much": {5, 3, 600, 800, false},
		"faster":                       {5, 3, 100, 60, false},
	} {
		h, told := record(append(times(c.earlier, ran{name: "test", ago: old, run: c.was}), times(c.recent, ran{name: "test", ago: new, run: c.is})...)...)
		r := JobNames(Named([]HostData{h}, told, now, Window), now)["acme/api"][0]
		if r.Regression != c.want || (r.Note != "") != c.want {
			t.Errorf("%s: %+v", name, r)
		}
		if name == "slower" && (r.Note != "typically 1m 40s in the last 48 hours, 1m before" || r.RecentP50S != 100 || r.EarlierP50S != 60 || r.P50S != 60) {
			t.Errorf("%+v", r)
		}
	}
	// Failed runs say when it broke, not how long it takes.
	h, told := record(append(times(5, ran{name: "test", ago: old, run: 60}), times(3, ran{name: "test", ago: new, run: 600, status: "failed"})...)...)
	if r := JobNames(Named([]HostData{h}, told, now, Window), now)["acme/api"][0]; r.Regression || r.Recent != 0 {
		t.Errorf("%+v", r)
	}
}
