package ci

import (
	"testing"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
)

func told(source, sha, status string, mr *gitlab.MR, js map[int64]gitlab.Job) gitlab.Info {
	return gitlab.Info{Source: source, SHA: sha, Status: status, MR: mr, Jobs: js, At: pnow}
}

// A merge request pushed once: GitLab started two pipelines for the commit, canceled one, and ran a third after the merge.
func TestAMergeRequestIsOneChange(t *testing.T) {
	stopped := pj(1, 50, "big", 0, 0, 7)
	stopped.Status, stopped.FailureReason = "failed", "job_canceled"
	lint := pj(4, 52, "big", 9, 9, 10)
	lint.Status = "failed"
	nightly := pj(5, 53, "big", 20, 20, 21)
	ps := Pipelines([]HostData{{Name: "ci-1", Jobs: []jobs.Job{stopped, pj(2, 51, "big", 0, 0, 6), pj(3, 52, "big", 8, 9, 12), lint, nightly}}}, pnow, Window)
	mr := &gitlab.MR{IID: 12, Title: "Login error on top"}
	info := map[int64]gitlab.Info{
		50: told("merge_request_event", "aaa", "canceled", mr, map[int64]gitlab.Job{1: {Name: "test"}}),
		51: told("push", "aaa", "success", nil, map[int64]gitlab.Job{2: {Name: "test"}}), // asked before the merge request existed
		52: told("push", "mmm", "success", mr, map[int64]gitlab.Job{3: {Name: "test"}, 4: {Name: "lint", Allowed: true}}),
		53: told("schedule", "mmm", "success", mr, map[int64]gitlab.Job{5: {Name: "test"}}),
	}
	alone := Changes(ps)
	if len(alone) != 4 {
		t.Fatalf("without GitLab nothing is joined: %d", len(alone))
	}
	for i := range ps {
		if ps[i].ID == 50 && ps[i].Status != Canceled {
			t.Errorf("the runner's own log says canceled: %s", ps[i].Status)
		}
		ps[i].Tell(info[ps[i].ID])
	}
	cs := Changes(ps)
	if len(cs) != 2 {
		t.Fatalf("%d changes, want the merge request and the nightly run: %+v", len(cs), cs)
	}
	c := cs[1]
	if c.MR == nil || c.Title != "Login error on top" || len(c.Pipelines) != 3 || c.Pipelines[0].ID != 50 || c.Pipelines[2].ID != 52 {
		t.Fatalf("%+v", c)
	}
	if c.Pipelines[0].Status != Canceled || c.Pipelines[2].Status != Warned || c.Status != Warned {
		t.Errorf("%s %s %s", c.Pipelines[0].Status, c.Pipelines[2].Status, c.Status)
	}
	// 0-7 both run, 7-8 nothing, 8-9 waits, 9-12 runs: an hour two pipelines share counts once.
	if c.All.RunS != 600 || c.All.WaitS != 60 || c.All.IdleS != 60 {
		t.Errorf("run %v wait %v idle %v", c.All.RunS, c.All.WaitS, c.All.IdleS)
	}
	if len(c.Twice) != 1 || c.Twice[0].S != 360 || len(c.Twice[0].Pipelines) != 2 || c.Twice[0].Jobs[0] != "test" {
		t.Errorf("the shorter copy of test is the waste: %+v", c.Twice)
	}
}

func TestAPipelineStartedAgainIsNoCopy(t *testing.T) {
	ps := Pipelines([]HostData{{Name: "ci-1", Jobs: []jobs.Job{pj(1, 50, "big", 0, 0, 5), pj(2, 51, "big", 6, 6, 9)}}}, pnow, Window)
	for i := range ps {
		ps[i].Tell(told("web", "aaa", "success", nil, map[int64]gitlab.Job{1: {Name: "test"}, 2: {Name: "test"}}))
	}
	cs := Changes(ps)
	if len(cs) != 1 || len(cs[0].Pipelines) != 2 || len(cs[0].Twice) != 0 {
		t.Fatalf("%+v", cs)
	}
}

func TestHowAPipelineStands(t *testing.T) {
	bad := pj(1, 50, "big", 0, 0, 5)
	bad.Status, bad.FailureReason = "failed", "script_failure"
	good := pj(2, 50, "big", 6, 6, 9)
	mk := func(js ...jobs.Job) Pipeline { return Pipelines([]HostData{{Name: "ci-1", Jobs: js}}, pnow, Window)[0] }
	if p := mk(bad, good); p.Status != Failed {
		t.Errorf("two jobs, one failed: %s", p.Status)
	}
	retried := map[int64]gitlab.Job{1: {Name: "test"}, 2: {Name: "test"}}
	p := mk(bad, good)
	if p.Tell(told("push", "a", "success", nil, retried)); p.Status != Passed {
		t.Errorf("a retry that passed: %s", p.Status)
	}
	p = mk(bad, good)
	if p.Tell(told("push", "a", "", nil, retried)); p.Status != Passed {
		t.Errorf("a job counts by its last run, whatever GitLab says of the pipeline: %s", p.Status)
	}
	for status, want := range map[string]string{"failed": Failed, "canceled": Canceled, "manual": Blocked, "running": Going, "pending": Going} {
		p := mk(good)
		if p.Tell(told("push", "a", status, nil, nil)); p.Status != want {
			t.Errorf("%s: %s, want %s", status, p.Status, want)
		}
	}
	next := map[int64]gitlab.Job{2: {Name: "test"}, 3: {Name: "deploy", Status: "pending", Tags: []string{"prod"}}, 5: {Name: "notify", Status: "pending"}}
	p = mk(good)
	if p.Tell(told("push", "a", "running", nil, next)); p.Status != InLine || p.Next == nil || p.Next.Name != "deploy" || p.Next.Tags[0] != "prod" {
		t.Errorf("its next job has no runner yet: %s %+v", p.Status, p.Next)
	}
	next[4] = gitlab.Job{Name: "scan", Status: "running"}
	p = mk(good)
	if p.Tell(told("push", "a", "running", nil, next)); p.Status != Going {
		t.Errorf("another job of it runs elsewhere: %s", p.Status)
	}
	old := told("push", "a", "success", nil, nil)
	old.At = pnow.Add(-59 * time.Minute)
	p = mk(bad)
	if p.Tell(old); p.Status != Failed {
		t.Errorf("GitLab was asked before the job failed: %s", p.Status)
	}
}

// While one pipeline of a change runs, the other may stand in line: that wait is real, and two waits at once count once.
func TestAChangeWaitsWhileAnyOfItsPipelinesDoes(t *testing.T) {
	ps := Pipelines([]HostData{{Name: "ci-1", Jobs: []jobs.Job{pj(1, 50, "big", 0, 0, 10), pj(2, 51, "big", 2, 6, 12), pj(3, 52, "big", 4, 8, 12)}}}, pnow, Window)
	for i := range ps {
		ps[i].Tell(told("push", "aaa", "success", nil, nil))
	}
	if c := Changes(ps)[0]; c.WaitS != 6*60 || c.All.WaitS != 0 {
		t.Errorf("waited %v, want 360 (minutes 2 to 8); on one clock %v", c.WaitS, c.All.WaitS)
	}
}
