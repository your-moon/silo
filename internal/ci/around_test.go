package ci

import (
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
)

func TestWhoWasInLineAroundAPipeline(t *testing.T) {
	h := slotted(2, 0,
		pj(1, 10, "big", 0, 0, 6),       // held a slot for the first 5 minutes of the wait
		pj(2, 10, "big", 0, 0, 4),       // its other job, at the same time: counted once
		pj(3, 11, "small", 0, 4, 9),     // took a slot while 50 waited
		pj(9, 50, "big", 1, 9, 20),      // the pipeline asked about
		pj(8, 50, "big", 1, 10, 12),     // its own second job is no neighbour
		pj(4, 12, "big", 10, 20, 21),    // waited while 50 ran
		pj(5, 13, "big", 19.95, 20, 21), // 3 s: nothing to name
		pj(6, 14, "big", 21, 22, 23))    // queued after 50 had ended
	// An old runner names no pipeline: such jobs stand for themselves, not together for "pipeline 0".
	h.Jobs = append(h.Jobs, pj(7, 0, "big", 11, 13, 14), pj(21, 0, "big", 14, 15, 16))
	away := slotted(1, 0, pj(20, 60, "big", 0, 5, 9)) // another host's line
	away.Name = "ci-2"
	hd := []HostData{h, away}
	var p Pipeline
	for _, x := range Pipelines(hd, pnow, Window) {
		if x.ID == 50 {
			p = x
		}
	}
	ahead, behind := Around(p, hd, pnow)
	if len(ahead) != 2 || ahead[0].PipelineID != 10 || ahead[0].Jobs != 2 || ahead[0].S != 300 || ahead[1].PipelineID != 11 || ahead[1].S != 300 {
		t.Errorf("ahead %+v", ahead)
	}
	if len(behind) != 3 || behind[0].PipelineID != 12 || behind[0].S != 600 || behind[1].PipelineID != 0 || behind[1].S != 120 || behind[2].S != 60 {
		t.Errorf("behind %+v", behind)
	}
}

// What still runs counts up to now, on both sides.
func TestRunningPipelinesAreNeighbours(t *testing.T) {
	h := slotted(2, 0, pj(9, 50, "big", 1, 9, 20))
	me := h.Jobs[0]
	take := func(id, pipeline int64, at time.Time, queued float64) jobs.Taken {
		return jobs.Taken{ID: id, PipelineID: pipeline, ProjectID: 7, Project: "acme/web", RunnerName: "big", Time: at, QueueS: queued}
	}
	h.Running = []jobs.Taken{
		take(1, 10, me.Start().Add(-2*time.Minute), 0),
		take(2, 11, me.Time.Add(-time.Minute), 180),
	}
	hd := []HostData{h}
	for _, p := range Pipelines(hd, pnow, Window) {
		if p.ID != 50 {
			continue
		}
		ahead, behind := Around(p, hd, pnow)
		if len(ahead) != 1 || ahead[0].PipelineID != 10 || ahead[0].S != 120 || len(behind) != 1 || behind[0].PipelineID != 11 || behind[0].S != 180 {
			t.Errorf("ahead %+v\nbehind %+v", ahead, behind)
		}
		return
	}
	t.Fatal("no pipeline 50")
}
