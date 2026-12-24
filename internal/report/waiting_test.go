package report

import (
	"slices"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/ci"
	gl "github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

func TestWaitingJobsAreGroupedAndSayWhatTheyWaitFor(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	hd := []ci.HostData{
		{Name: "ci-1", // one slot, taken
			Jobs:    []jobs.Job{{ID: 1, ProjectID: 7, Project: "acme/api", PipelineID: 40, RunnerName: "big", Slots: 1, Time: ago(30)}},
			Running: []jobs.Taken{{ID: 2, ProjectID: 7, Project: "acme/api", PipelineID: 40, RunnerName: "big", Slots: 1, Time: ago(5)}}},
		{Name: "ci-2", // two slots, idle
			Jobs: []jobs.Job{{ID: 3, ProjectID: 8, Project: "acme/web", PipelineID: 41, RunnerName: "small", Slots: 2, Time: ago(60)}}},
	}
	told := func(project, pipeline int64) gl.Info {
		return map[int64]gl.Info{
			40: {Jobs: map[int64]gl.Job{1: {Tags: []string{"docker", "big"}}, 2: {}}},
			41: {Jobs: map[int64]gl.Job{3: {Tags: []string{"small"}}}},
		}[pipeline]
	}
	job := func(id, pipeline int64, min int, stuck bool, tags ...string) gl.Pending {
		return gl.Pending{ProjectID: 7, Project: "acme/api", PipelineID: pipeline, JobID: id, Name: "j", Tags: tags, Stuck: stuck, Since: ago(min), Ref: "main", By: "Ana Example"}
	}
	q := gl.Queue{At: ago(1), Heard: ago(1), Jobs: []gl.Pending{
		job(10, 100, 3, false, "docker"), job(11, 100, 3, false, "docker"),
		job(12, 101, 9, false, "big"),
		job(13, 102, 2, false, "small"),
		job(14, 103, 1, true, "light"),
		job(15, 104, 4, false, "arm"),
	}}
	q.Jobs[2].MR = &gl.MR{IID: 12, Title: "Login error on top"}
	lives := map[string]Live{"ci-1": {Fresh: true}, "ci-2": {Fresh: true}}
	ask := func(q gl.Queue) WaitingPage {
		return Waiting(q, "", true, hd, lives, now, "https://gitlab.example.com", told, func(id int64) bool { return id == 100 }, nil)
	}
	pg := ask(q)
	if !pg.Known || pg.Waiting != 5 || pg.Stuck != 1 || pg.AskedS != 60 || len(pg.Groups) != 5 {
		t.Fatalf("%+v", pg)
	}
	var order []int64
	by := map[int64]waitingGroup{}
	for _, g := range pg.Groups {
		order = append(order, g.PipelineID)
		by[g.PipelineID] = g
	}
	if !slices.Equal(order, []int64{103, 101, 104, 100, 102}) {
		t.Errorf("stuck first, then the oldest: %v", order)
	}
	if g := by[103]; !g.Stuck || len(g.Hosts) != 0 || g.Ahead != 0 {
		t.Errorf("stuck: %+v", g)
	}
	if g := by[101]; g.Title != "Login error on top" || g.MR != 12 || !slices.Equal(g.Hosts, []string{"ci-1"}) || g.Free || g.Ahead != 0 || g.SinceS != 540 ||
		g.Link != "https://gitlab.example.com/acme/api/-/pipelines/101" || g.Known {
		t.Errorf("first in line: %+v", g)
	}
	if g := by[100]; g.Title != "main" || len(g.Jobs) != 2 || !slices.Equal(g.Hosts, []string{"ci-1"}) || g.Ahead != 1 || !g.Known {
		t.Errorf("behind the older job for the same server: %+v", g)
	}
	if g := by[102]; !slices.Equal(g.Hosts, []string{"ci-2"}) || !g.Free || g.Ahead != 0 {
		t.Errorf("another server has a free slot: %+v", g)
	}
	if g := by[104]; len(g.Hosts) != 0 || g.Ahead != 0 {
		t.Errorf("no server here ran that tag: %+v", g)
	}
	q.At = ago(4) // one project has not answered for a while, the others just did
	if pg := ask(q); !pg.Known || pg.AskedS != 240 {
		t.Errorf("%+v", pg)
	}
	q.At, q.Heard = ago(5), ago(5)
	if pg := ask(q); pg.Known || len(pg.Groups) != 0 || pg.AskedS != 300 {
		t.Errorf("an old answer is not what waits now: %+v", pg)
	}
	if pg := ask(gl.Queue{}); pg.Known || pg.AskedS != -1 {
		t.Errorf("never asked: %+v", pg)
	}
}

// The server has room for more jobs, but the only runner that takes these is at its own limit.
func TestWaitingIsNotFreeWhenTheRunnerIsAtItsLimit(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	told := func(int64, int64) gl.Info {
		return gl.Info{Jobs: map[int64]gl.Job{1: {Tags: []string{"shared"}}, 2: {Tags: []string{"shared"}}}}
	}
	free := func(limit int) bool {
		hd := []ci.HostData{{Name: "ci-1",
			Snap:    &scan.Snapshot{Runner: &scan.RunnerConfig{Concurrent: 8, Runners: []scan.RunnerLimit{{Name: "shared", Limit: limit}, {Name: "other"}}}},
			Jobs:    []jobs.Job{{ID: 1, ProjectID: 7, Project: "acme/api", PipelineID: 40, RunnerName: "shared", Slots: 8, Time: now.Add(-time.Hour)}},
			Running: []jobs.Taken{{ID: 2, ProjectID: 7, Project: "acme/api", PipelineID: 40, RunnerName: "shared", Slots: 8, Time: now.Add(-time.Minute)}}}}
		q := gl.Queue{At: now, Heard: now, Jobs: []gl.Pending{{ProjectID: 7, Project: "acme/api", PipelineID: 41, JobID: 9, Name: "j", Tags: []string{"shared"}, Since: now.Add(-time.Minute)}}}
		pg := Waiting(q, "", true, hd, map[string]Live{"ci-1": {Fresh: true}}, now, "", told, func(int64) bool { return false }, nil)
		return pg.Groups[0].Free
	}
	if free(1) {
		t.Error("the runner is at its limit of 1")
	}
	if !free(2) || !free(0) {
		t.Error("the runner may take another")
	}
}
