package ci

import (
	"regexp"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

func wasted(h HostData, told func(project, pipeline int64) gitlab.Info) Insights {
	return Wasted([]HostData{h}, nil, told, now, Window, nil)
}

func TestShortJobsInALongLineBelongInAFastLane(t *testing.T) {
	runs := times(5, ran{name: "lint", ago: time.Hour, run: 20, wait: 600})
	runs = append(runs, times(5, ran{name: "test", ago: time.Hour, run: 480, wait: 600})...)                    // long itself
	runs = append(runs, times(4, ran{name: "rare", ago: time.Hour, run: 5, wait: 600})...)                      // too few runs
	runs = append(runs, times(5, ran{name: "quick", ago: time.Hour, run: 5, wait: 0, runner: "light"})...)      // its runner has no line
	runs = append(runs, times(4, ran{name: "spiky", ago: time.Hour, run: 20, wait: 600})...)                    // usually short
	runs = append(runs, ran{name: "spiky", ago: time.Hour, run: 500, wait: 600})                                // but not always
	runs = append(runs, times(5, ran{name: "format", ago: time.Hour, run: 30, wait: 900})...)                   // waits longest
	runs = append(runs, times(3, ran{name: "format", ago: time.Hour, run: 30, wait: 600, status: "failed"})...) // a failure is no sample
	h, told := record(runs...)
	q := wasted(h, told).Queue
	if q.Worst == nil || q.Worst.Runner != "big" || q.TotalS != q.Worst.TotalS || q.TotalS != (5+5+4+5+3)*600+5*900 {
		t.Errorf("%+v, worst %+v", q.TotalS, q.Worst)
	}
	if len(q.Lanes) != 2 || q.Lanes[0].Job != "format" || q.Lanes[1].Job != "lint" {
		t.Fatalf("%+v", q.Lanes)
	}
	if l := q.Lanes[1]; l.Runner != "big" || l.Host != "ci-1" || l.Runs != 5 || l.P50S != 20 || l.WaitP90S != 600 || l.WaitS != 3000 {
		t.Errorf("%+v", l)
	}
	if in := wasted(h, nil); in.Named || len(in.Queue.Lanes) != 0 || in.Queue.TotalS != q.TotalS {
		t.Errorf("without names the wait is still known: %+v", in)
	}
}

func TestFlakyJobsAreRankedByTheTimeTheyCost(t *testing.T) {
	h, told := record(
		ran{name: "e2e", sha: "a", ago: 5 * time.Hour, run: 300, status: "failed"}, ran{name: "e2e", sha: "a", ago: 4 * time.Hour, run: 300, status: "failed"}, ran{name: "e2e", sha: "a", ago: 3 * time.Hour, run: 320},
		ran{name: "e2e", sha: "b", ago: time.Hour, run: 310},
		ran{name: "unit", sha: "a", ago: time.Hour, run: 40, status: "failed"}, ran{name: "unit", sha: "a", ago: time.Hour, run: 40},
		ran{name: "lint", sha: "a", ago: time.Hour, run: 999, status: "failed"},
	)
	in := wasted(h, told)
	if len(in.Flaky) != 2 || in.FlakyS != 640 {
		t.Fatalf("%v %+v", in.FlakyS, in.Flaky)
	}
	if f := in.Flaky[0]; f.Job != "e2e" || f.Flakes != 2 || f.Runs != 4 || f.Rate != .5 || f.WastedS != 600 || f.ExamplePipelineID != 2 {
		t.Errorf("%+v", f)
	}
}

func TestCopiesOfACommitAreAddedUpPerProject(t *testing.T) {
	changes := []Change{
		{Project: "acme/api", ProjectID: 7, Pipelines: []Pipeline{{ID: 1, Source: "push"}, {ID: 2, Source: "merge_request_event"}}, Twice: []Twice{{SHA: "a", Pipelines: []int64{1, 2}, S: 100}}},
		{Project: "acme/api", ProjectID: 7, Pipelines: []Pipeline{{ID: 3, Source: "push"}, {ID: 4, Source: "push"}}, Twice: []Twice{{SHA: "b", Pipelines: []int64{3, 4}, S: 50}}},
		{Project: "acme/web", ProjectID: 8, Pipelines: []Pipeline{{ID: 5, Source: "api"}, {ID: 6, Source: "push"}}, Twice: []Twice{{SHA: "c", Pipelines: []int64{5, 6}, S: 400}}},
		{Project: "acme/ok", ProjectID: 9, Pipelines: []Pipeline{{ID: 7}}},
	}
	in := Wasted(nil, changes, nil, now, Window, nil)
	want := []Copies{{"acme/web", 8, 1, 400, false, 6}, {"acme/api", 7, 2, 150, true, 4}}
	if in.CopiesS != 550 || len(in.Copies) != 2 || in.Copies[0] != want[0] || in.Copies[1] != want[1] {
		t.Errorf("%v %+v", in.CopiesS, in.Copies)
	}
}

func TestClearedColdAndRepeatedCaches(t *testing.T) {
	gb := int64(1) << 30
	a := host("ci-1", dir("go-build/build", "job-cache", 20*gb, now), scan.Item{Kind: scan.KindVolume, Name: "runner-x-project-7-concurrent-0-cache", Size: gb})
	b := host("ci-2", dir("go-build/build", "job-cache", 5*gb, now), scan.Item{Kind: scan.KindVolume, Name: "runner-x-project-8-concurrent-0-cache", Size: gb})
	a.Jobs = []jobs.Job{{ID: 1, ProjectID: 7, Project: "acme/api", RunnerName: "r1", Status: "success", Time: now}}
	b.Jobs = []jobs.Job{{ID: 2, ProjectID: 7, Project: "acme/api", RunnerName: "r2", Status: "success", Time: now}}
	a.Snap.Evictions = []scan.Eviction{{Time: now.Add(-time.Hour), Bytes: gb}, {Time: now.Add(-8 * day), Bytes: 100 * gb}}
	b.Snap.Evictions = []scan.Eviction{{Time: now.Add(-time.Hour), Bytes: 2 * gb}, {Time: now.Add(-2 * day), Bytes: 2 * gb}}
	c := Wasted([]HostData{a, b}, nil, nil, now, Window, map[string][]string{"docker": {"r1", "r2"}}).Cache
	if c.Evictions != 3 || c.EvictedBytes != 5*gb || len(c.Hosts) != 2 || c.Hosts[0] != (HostEvictions{"ci-2", 2, 4 * gb}) {
		t.Errorf("%+v", c)
	}
	if c.Copied != 1 || c.CopyBytes != 5*gb {
		t.Errorf("only the copy beyond the largest is too many: %d, %d", c.Copied, c.CopyBytes)
	}
	if len(c.Cold) != 1 || c.Cold[0].Project != "acme/api" || c.Cold[0].Host != "ci-2" || len(c.Cold[0].Kinds) != 1 {
		t.Errorf("%+v", c.Cold)
	}
}

func TestItemsNobodyOwnsComeWithARuleThatTakesThem(t *testing.T) {
	big := int64(MinUnowned)
	h := host("ci-1",
		scan.Item{Kind: scan.KindVolume, Name: "shop.data", Owner: "unknown", Size: big},
		scan.Item{Kind: scan.KindVolume, Name: "small", Owner: "unknown", Size: big - 1},
		scan.Item{Kind: scan.KindVolume, Name: "owned", Owner: "team-b", Size: 9 * big},
		scan.Item{Kind: scan.KindDir, Name: "remote", Path: "/mnt/x", Owner: "unknown", Size: 9 * big, Remote: "virtiofs"},
		scan.Item{Kind: scan.KindDir, Name: "old", Path: "/srv/old (1)", Owner: "unknown", Size: 5 * big},
		scan.Item{Kind: scan.KindImage, Name: "reg:5000/app:v1 (+1 tags)", Ref: "reg:5000/app:v1", Owner: "unknown", Size: 4 * big},
		scan.Item{Kind: scan.KindImage, Name: "reg:5000/tool", Ref: "reg:5000/tool", Owner: "unknown", Size: 3 * big},
		scan.Item{Kind: scan.KindImage, Name: "<untagged> abc", Ref: "sha256:abc", Owner: "unknown", Size: 2 * big})
	got := wasted(h, nil).Unowned
	want := []struct {
		name  string
		takes []string
		not   []string
	}{
		{"old", []string{"/srv/old (1)"}, []string{"/srv/old (1)/x", "/srv/old 1"}},
		{"reg:5000/app:v1 (+1 tags)", []string{"reg:5000/app:v1", "reg:5000/app:v2", "reg:5000/app@sha256:1"}, []string{"reg:5000/app2:v1", "my-reg:5000/app:v1"}},
		{"reg:5000/tool", []string{"reg:5000/tool"}, []string{"reg:5000/tools"}},
		{"<untagged> abc", []string{"sha256:abc", "sha256:def"}, []string{"app:v1"}},
		{"shop.data", []string{"shop.data"}, []string{"shopxdata", "shop.data2"}},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, w := range want {
		if got[i].Name != w.name {
			t.Errorf("%d: %+v, want %s: the largest first", i, got[i], w.name)
			continue
		}
		re := regexp.MustCompile(got[i].Match)
		for _, s := range w.takes {
			if !re.MatchString(s) {
				t.Errorf("%s does not take %s", got[i].Match, s)
			}
		}
		for _, s := range w.not {
			if re.MatchString(s) {
				t.Errorf("%s takes %s too", got[i].Match, s)
			}
		}
	}
}
