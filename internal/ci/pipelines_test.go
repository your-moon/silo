package ci

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
)

var pnow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// pj is a job of pipeline p that was queued at minute q, started at s and ended at e, counted from an hour ago.
func pj(id, p int64, runner string, q, s, e float64) jobs.Job {
	t0 := pnow.Add(-time.Hour)
	return jobs.Job{ID: id, PipelineID: p, ProjectID: 7, Project: "acme/api", Status: "success", RunnerName: runner,
		Time: t0.Add(time.Duration(e * float64(time.Minute))), DurationS: (e - s) * 60, QueueKnown: true, QueueS: (s - q) * 60}
}

func TestPipelineTimeIsBookedOnceAsRunningWaitingOrIdle(t *testing.T) {
	// 0-6 waits for big, 6-8 runs; 8-9 the second job waits while a third runs (running wins); 9-10 runs;
	// 10-30 nothing; 30-31 waits for small; 31-32 runs.
	ps := Pipelines([]HostData{
		{Name: "ci-1", Jobs: []jobs.Job{pj(1, 50, "big", 0, 6, 8), pj(2, 50, "big", 8, 9, 10)}},
		{Name: "ci-2", Jobs: []jobs.Job{pj(3, 50, "small", 8, 8, 9), pj(4, 50, "small", 30, 31, 32)}},
	}, pnow, Window)
	if len(ps) != 1 || len(ps[0].Jobs) != 4 {
		t.Fatalf("a pipeline that ran on two hosts is one pipeline: %+v", ps)
	}
	p := ps[0]
	if p.WaitS != 7*60 || p.RunS != 5*60 || p.IdleS != 20*60 {
		t.Errorf("wait %v run %v idle %v, want 420 300 1200", p.WaitS, p.RunS, p.IdleS)
	}
	if got := p.End.Sub(p.Start).Seconds(); got != p.WaitS+p.RunS+p.IdleS {
		t.Errorf("the parts add up to %v, the pipeline took %v", p.WaitS+p.RunS+p.IdleS, got)
	}
	var kinds []string
	for _, s := range p.Segs {
		kinds = append(kinds, s.Kind)
	}
	if got := strings.Join(kinds, " "); got != "wait run idle wait run" {
		t.Errorf("segments %s", got)
	}
	if p.WaitedFor != "big" || p.WaitedHost != "ci-1" || p.Why != "Waited 7m of 12m for big" {
		t.Errorf("%q for %q on %q", p.Why, p.WaitedFor, p.WaitedHost)
	}
}

func TestPipelineNamesItsOneLongJob(t *testing.T) {
	p := Pipelines([]HostData{{Name: "ci-1", Jobs: []jobs.Job{pj(1, 50, "a", 0, 0, 1), pj(2, 50, "b", 1, 2, 12)}}}, pnow, Window)[0]
	if p.Why != "One job ran 10m of 12m on b, waited 1m" {
		t.Errorf("%q", p.Why)
	}
}

func TestPipelinesWithoutARecordedWaitSaySo(t *testing.T) {
	old := pj(1, 50, "a", 0, 0, 1)
	old.QueueKnown = false
	none := pj(2, 0, "a", 0, 0, 1)
	ps := Pipelines([]HostData{{Name: "ci-1", Jobs: []jobs.Job{old, none}}}, pnow, Window)
	if len(ps) != 1 || ps[0].WaitKnown || ps[0].WaitS != 0 {
		t.Fatalf("%+v", ps)
	}
}

func TestActivitySplitsAJobBetweenTheHoursItSpans(t *testing.T) {
	now := time.Date(2026, 3, 2, 12, 30, 0, 0, time.UTC)
	job := func(end time.Time, run, wait time.Duration) jobs.Job {
		return jobs.Job{ID: end.Unix(), Time: end, DurationS: run.Seconds(), QueueKnown: true, QueueS: wait.Seconds()}
	}
	hs := Activity([]HostData{{Name: "ci-1", Jobs: []jobs.Job{
		job(now, 40*time.Minute, 20*time.Minute),          // queued 11:30, ran 11:50 to 12:30
		job(Hour0(now).Add(10*time.Minute), time.Hour, 0), // started before the week: only its end counts
		job(Hour0(now).Add(-time.Hour), time.Minute, 0),   // before the week
	}}}, now)
	if len(hs) != WeekHours {
		t.Fatalf("%d hours", len(hs))
	}
	if a := hs[WeekHours-2]; a.WaitS != 20*60 || a.RunS != 10*60 || a.Jobs != 1 {
		t.Errorf("11:00: %+v", a)
	}
	if a := hs[WeekHours-1]; a.WaitS != 0 || a.RunS != 30*60 || a.Jobs != 0 {
		t.Errorf("12:00: %+v", a)
	}
	if hs[0].RunS != 10*60 || hs[0].Jobs != 0 {
		t.Errorf("first hour: %+v", hs[0])
	}
}

func TestQueueRanksRunnersByTotalWait(t *testing.T) {
	unknown := pj(9, 51, "big", 0, 0, 1)
	unknown.QueueKnown = false
	rs, ps := Queue([]HostData{
		{Name: "ci-1", Jobs: []jobs.Job{pj(1, 50, "big", 0, 6, 8), pj(2, 50, "big", 0, 7, 9), pj(5, 50, "big", 9, 9, 10), unknown}},
		{Name: "ci-2", Jobs: []jobs.Job{pj(3, 50, "small", 8, 9, 10)}},
	}, pnow, Window)
	if len(rs) != 2 || rs[0].Runner != "big" || rs[0].TotalS != 13*60 || rs[0].Jobs != 4 || rs[0].Known != 3 {
		t.Fatalf("%+v", rs)
	}
	if rs[0].Peak != 2 {
		t.Errorf("peak %d: 6-8 and 7-9 overlap, 9-10 starts when 7-9 ends", rs[0].Peak)
	}
	var hourly int
	for _, h := range rs[0].Hours {
		hourly += h.Jobs
	}
	if len(rs[0].Hours) != WeekHours || hourly != 3 {
		t.Errorf("%d hours holding %d jobs", len(rs[0].Hours), hourly)
	}
	if len(ps) != 1 || ps[0].Runner != "big" || ps[0].Host != "ci-1" || ps[0].TotalS != 14*60 {
		t.Errorf("%+v", ps)
	}
}
