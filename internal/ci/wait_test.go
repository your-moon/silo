package ci

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

// slotted is a host that runs n jobs at once, with the limit given for runner "big".
func slotted(n, limit int, js ...jobs.Job) HostData {
	for i := range js {
		js[i].Slots = n
	}
	return HostData{Name: "ci-1", Jobs: js, Snap: &scan.Snapshot{Runner: &scan.RunnerConfig{Concurrent: n, Runners: []scan.RunnerLimit{{Name: "big", Limit: limit}}}}}
}

func TestAWaitNamesTheJobsThatHeldTheSlots(t *testing.T) {
	h := slotted(2, 0,
		pj(1, 10, "big", 0, 0, 12),     // held a slot all the time
		pj(2, 11, "small", 0, 0, 4),    // the other one, in turns
		pj(3, 12, "big", 3, 4, 10),     // queued after 9 and still first
		pj(9, 50, "big", 2, 10.05, 11), // 3 s after the slot came free: a handover, not a free slot
		pj(4, 13, "big", 9, 11, 12))
	h.Jobs = append(h.Jobs, pj(5, 14, "big", 1, 10, 10.02)) // queued before 9
	w, ok := h.ExplainWait(9, pnow)
	if !ok || w.Slots != 2 || w.FreeS != 0 || int(w.FullS+.5) != 483 {
		t.Fatalf("%+v", w)
	}
	if w.Ahead != 2 || w.Later != 1 {
		t.Errorf("ahead %d, later %d", w.Ahead, w.Later)
	}
	var got []int64
	for _, x := range w.Holders {
		got = append(got, x.ID)
	}
	if len(got) != 4 || got[0] != 1 || got[1] != 3 || got[2] != 2 || int(w.Holders[2].HeldS+.5) != 120 {
		t.Errorf("the longest first, clipped to the wait: %+v", w.Holders)
	}
	if w.Why != "ci-1 runs 2 jobs at a time and both were taken." {
		t.Errorf("%q", w.Why)
	}
}

func TestAWaitForTheRunnersOwnLimit(t *testing.T) {
	h := slotted(4, 1, pj(1, 10, "big", 0, 0, 10), pj(2, 11, "small", 0, 0, 10), pj(9, 50, "big", 1, 10, 11))
	w, _ := h.ExplainWait(9, pnow)
	if w.LimitS != 9*60 || w.FullS != 0 || w.Why != "big runs 1 job at a time and was busy." {
		t.Errorf("%+v", w)
	}
}

func TestAFreeSlotIsSaidAndNotExplainedAway(t *testing.T) {
	h := slotted(2, 0, pj(1, 10, "big", 0, 0, 5), pj(2, 11, "big", 0, 0, 4), pj(9, 50, "big", 0, 10, 11))
	w, _ := h.ExplainWait(9, pnow)
	if w.FullS != 4*60 || w.FreeS != 6*60 || !strings.Contains(w.Why, "For 6m a slot was free and the runner did not take the job; its log does not say why.") {
		t.Errorf("%+v", w)
	}
}

func TestARunningJobHoldsItsSlotUntilNow(t *testing.T) {
	h := slotted(1, 0, pj(9, 50, "big", 0, 59, 60))
	h.Jobs = nil
	h.Running = []jobs.Taken{{ID: 9, Time: pnow.Add(-time.Minute), QueueS: 600, PipelineID: 50, ProjectID: 7, Project: "acme/api", RunnerName: "big", Slots: 1}}
	h.Jobs = append(h.Jobs, pj(1, 50, "big", 0, 30, 59))
	w, ok := h.ExplainWait(9, pnow)
	if !ok || len(w.Holders) != 1 || !w.Holders[0].Same || w.FullS != 600 {
		t.Fatalf("%v %+v", ok, w)
	}
	ps := Pipelines([]HostData{h}, pnow, Window)
	if len(ps) != 1 || !ps[0].Running || ps[0].Status == Failed || !ps[0].End.Equal(pnow) || len(ps[0].Jobs) != 2 || ps[0].Jobs[1].RunS != 60 || ps[0].Jobs[1].Status != StatusRunning {
		t.Fatalf("%+v", ps)
	}
	h.Jobs = append(h.Jobs, pj(9, 50, "big", 49, 59, 60)) // its end arrived with a scan, the live file is a minute behind
	if ps := Pipelines([]HostData{h}, pnow, Window); ps[0].Running || len(ps[0].Jobs) != 2 {
		t.Errorf("a job that ended does not run: %+v", ps[0])
	}
}

func TestWithoutTheSlotsNothingIsClaimed(t *testing.T) {
	h := HostData{Name: "ci-1", Jobs: []jobs.Job{pj(1, 10, "big", 0, 0, 10), pj(9, 50, "big", 0, 10, 11)}}
	if w, _ := h.ExplainWait(9, pnow); w.Slots != 0 || w.FreeS != 0 || w.Why != "How many jobs this host runs at once is not recorded." {
		t.Errorf("%+v", w)
	}
	old := pj(1, 10, "big", 0, 5, 10)
	old.QueueKnown = false
	if _, ok := (HostData{Jobs: []jobs.Job{old}}).ExplainWait(1, pnow); ok {
		t.Error("a wait nobody logged cannot be explained")
	}
}
