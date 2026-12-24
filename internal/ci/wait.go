package ci

import (
	"fmt"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/jobs"
)

// StatusRunning is the status of a job that has not ended.
const StatusRunning = "running"

// Holder is a job that held one of the host's slots while another waited.
type Holder struct {
	Job
	HeldS    float64   // of the wait
	From, To time.Time // clipped to the wait
	Same     bool      // of the waiting job's own pipeline
}

// Job names a job for a page.
type Job struct {
	ID, PipelineID int64
	ProjectID      int64
	Project        string
	Runner         string
	Status         string
}

// Wait says what one job waited for, from the runner's own journal. A gitlab-runner takes a job only while fewer than
// its "concurrent" run on the host and fewer than its own "limit" on that runner.
type Wait struct {
	S       float64
	Slots   int     // jobs the host runs at once (0: not known, and then nothing below is)
	Limit   int     // jobs this runner runs at once (0: no limit of its own, or not known)
	FullS   float64 // every slot of the host was taken
	LimitS  float64 // the host had a free slot and this runner was at its own limit
	FreeS   float64 // neither, for longer than a handover: the runner could have taken it
	Ahead   int     // jobs of the host that started in the meantime
	Later   int     // of those, queued after this one
	Holders []Holder
	Why     string
}

const (
	// handover is the longest a slot stands empty between two jobs because the runner asks GitLab only every few
	// seconds. Such a gap counts as taken: another job got the slot.
	handover = 10
	// freeWorth is how long a slot must have been free, beyond handovers, to be worth saying.
	freeWorth = 30
)

type span struct {
	Job
	from, to time.Time
	queued   time.Time // zero: not known
}

// spans are all jobs the host's journal knows, the running ones up to now.
func (h HostData) spans(now time.Time) []span {
	out := make([]span, 0, len(h.Jobs)+len(h.Running))
	for _, j := range h.Jobs {
		s := span{Job: Job{j.ID, j.PipelineID, j.ProjectID, projKey(j.ProjectID, j.Project), runnerLabel(j), j.Status}, from: j.Start(), to: j.Time}
		if j.QueueKnown {
			s.queued = j.Queued()
		}
		out = append(out, s)
	}
	for _, t := range h.running() {
		out = append(out, span{Job: Job{t.ID, t.PipelineID, t.ProjectID, projKey(t.ProjectID, t.Project), runnerLabel(asJob(t)), StatusRunning},
			from: t.Time, to: now, queued: t.Time.Add(-time.Duration(t.QueueS * float64(time.Second)))})
	}
	return out
}

func asJob(t jobs.Taken) jobs.Job {
	return jobs.Job{ID: t.ID, ProjectID: t.ProjectID, Project: t.Project, Runner: t.Runner, RunnerName: t.RunnerName, PipelineID: t.PipelineID}
}

// running are the jobs still running: one that also has a result ended after the host last reported.
func (h HostData) running() []jobs.Taken {
	if len(h.Running) == 0 {
		return nil
	}
	done := map[int64]bool{}
	for _, j := range h.Jobs {
		done[j.ID] = true
	}
	var out []jobs.Taken
	for _, t := range h.Running {
		if !done[t.ID] {
			out = append(out, t)
		}
	}
	return out
}

// SlotsOf is how many jobs the host runs at once: what its runner logged last, else its config.
func (h HostData) SlotsOf() int {
	n, at := 0, time.Time{}
	for _, j := range h.Jobs {
		if j.Slots > 0 && j.Time.After(at) {
			n, at = j.Slots, j.Time
		}
	}
	for _, t := range h.Running {
		if t.Slots > 0 && t.Time.After(at) {
			n, at = t.Slots, t.Time
		}
	}
	if n == 0 && h.Snap != nil && h.Snap.Runner != nil {
		n = h.Snap.Runner.Concurrent
	}
	return n
}

// ExplainWait says why job id waited. ok is false for a job this host does not know or whose wait it did not log.
func (h HostData) ExplainWait(id int64, now time.Time) (w Wait, ok bool) {
	var me *span
	all := h.spans(now)
	for i := range all {
		if all[i].ID == id {
			me = &all[i]
		}
	}
	if me == nil || me.queued.IsZero() {
		return w, false
	}
	for _, j := range h.Jobs {
		if j.ID == id {
			w.Slots = j.Slots
		}
	}
	for _, t := range h.Running {
		if t.ID == id {
			w.Slots = t.Slots
		}
	}
	if w.Slots == 0 {
		w.Slots = h.SlotsOf()
	}
	if h.Snap != nil {
		w.Limit = h.Snap.Runner.LimitOf(me.Runner)
	}
	a, b := me.queued, me.from
	w.S = b.Sub(a).Seconds()
	type edge struct {
		t    time.Time
		d    int
		mine bool
	}
	edges := []edge{{t: a}, {t: b}}
	for _, s := range all {
		if s.ID == id || !s.from.Before(b) || !s.to.After(a) {
			continue
		}
		if s.from.After(a) {
			w.Ahead++
			if s.queued.After(a) {
				w.Later++
			}
		}
		x := Holder{Job: s.Job, From: s.from, To: s.to, Same: s.PipelineID > 0 && s.PipelineID == me.PipelineID && s.ProjectID == me.ProjectID}
		if x.From.Before(a) {
			x.From = a
		}
		if x.To.After(b) {
			x.To = b
		}
		x.HeldS = x.To.Sub(x.From).Seconds()
		w.Holders = append(w.Holders, x)
		edges = append(edges, edge{x.From, 1, s.Runner == me.Runner}, edge{x.To, -1, s.Runner == me.Runner})
	}
	sort.SliceStable(edges, func(i, j int) bool { return edges[i].t.Before(edges[j].t) })
	n, mine := 0, 0
	gap := 0.0 // how long a slot has been free now
	settle := func() {
		if gap > handover {
			w.FreeS += gap
		} else {
			w.FullS += gap
		}
		gap = 0
	}
	for i, e := range edges {
		if i > 0 && w.Slots > 0 {
			d := e.t.Sub(edges[i-1].t).Seconds()
			switch {
			case d <= 0:
			case n >= w.Slots:
				settle()
				w.FullS += d
			case w.Limit > 0 && mine >= w.Limit:
				settle()
				w.LimitS += d
			default:
				gap += d
			}
		}
		n += e.d
		if e.mine {
			mine += e.d
		}
	}
	if w.S > handover {
		settle()
	} else {
		w.FreeS += gap
	}
	sort.SliceStable(w.Holders, func(i, j int) bool {
		if w.Holders[i].HeldS != w.Holders[j].HeldS {
			return w.Holders[i].HeldS > w.Holders[j].HeldS
		}
		return w.Holders[i].ID < w.Holders[j].ID
	})
	w.Why = w.say(h.Name, me.Runner)
	return w, true
}

func (w Wait) say(host, runner string) string {
	slots := func() string {
		if w.Slots == 1 {
			return fmt.Sprintf("%s runs 1 job at a time and it was taken", host)
		}
		all := "all were taken"
		if w.Slots == 2 {
			all = "both were taken"
		}
		return fmt.Sprintf("%s runs %d jobs at a time and %s", host, w.Slots, all)
	}
	limit := func() string {
		return fmt.Sprintf("%s runs %s at a time and was busy", runner, count(w.Limit, "job"))
	}
	of := func(s float64) string {
		if w.S-s < max(5, w.S*.02) {
			return "" // all of it
		}
		return " for " + Secs(s) + " of it"
	}
	free := ""
	if w.FreeS >= freeWorth {
		free = fmt.Sprintf(" For %s a slot was free and the runner did not take the job; its log does not say why.", Secs(w.FreeS))
	}
	switch {
	case w.S < 1:
		return "It did not wait."
	case w.Slots == 0:
		return "How many jobs this host runs at once is not recorded."
	case w.FullS >= w.LimitS && w.FullS >= w.S/2:
		return slots() + of(w.FullS) + "." + free
	case w.LimitS >= w.S/2:
		return limit() + of(w.LimitS) + "." + free
	case free != "":
		if w.FullS >= 1 {
			return slots() + of(w.FullS) + "." + free
		}
		return free[1:]
	}
	return "A slot was free: this is how long the runner took to ask GitLab for a job."
}

func count(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}
