package ci

import (
	"fmt"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
)

// This file answers a developer's two questions from the runners' own journals: why did my pipeline take long, and
// where did it queue. The runner logs no job name, stage or `needs`, so nothing here guesses at them.

// PipelineJob is one job of a pipeline on the clock.
type PipelineJob struct {
	ID            int64
	Host, Runner  string
	Status        string
	FailureReason string
	Name, Stage   string    // as GitLab calls it, empty until it was asked
	Allowed       bool      // it may fail without failing the pipeline
	Queued, Start time.Time // equal when the wait is not known
	End           time.Time
	WaitS, RunS   float64
	WaitKnown     bool
	QueueSize     int64 // jobs waiting for that runner when it took this one
}

// Canceled is true for a job somebody, or a newer pipeline, stopped.
func (j PipelineJob) Canceled() bool {
	return jobs.Job{Status: j.Status, FailureReason: j.FailureReason}.Canceled()
}

// Failed is true for a job that ended badly by itself.
func (j PipelineJob) Failed() bool {
	return j.Status != StatusRunning && jobs.Job{Status: j.Status, FailureReason: j.FailureReason}.Failed()
}

// How a pipeline stands.
const (
	Passed   = "passed"
	Warned   = "warned" // passed, though a job that may fail did
	Failed   = "failed"
	Canceled = "canceled"
	Blocked  = "manual" // the next step waits for somebody to start it
	Going    = "running"
	InLine   = "queued" // nothing of it runs, and GitLab has a job of it that no runner took yet
)

// What a pipeline was doing in a stretch of time.
const (
	SegRun  = "run"  // at least one job was running
	SegWait = "wait" // none was running and at least one was queued
	SegIdle = "idle" // neither: a manual step, a later retry, or a runner Silo does not see
)

// Seg is a stretch of a pipeline's life; the segments follow each other from its first queued job to its last end.
type Seg struct {
	Kind string
	S    float64
}

// Pipeline is one pipeline as the runners saw it.
type Pipeline struct {
	ID         int64
	Project    string
	ProjectID  int64
	Status     string // GitLab's word once it was asked, before that what the jobs' own results add up to
	Running    bool   // a job is running now, so End is now
	Start, End time.Time
	RunS       float64 // time with a job running
	WaitS      float64 // time with jobs only queued: what a free runner would have saved
	IdleS      float64
	WaitKnown  bool // every job's wait is known
	Segs       []Seg
	Jobs       []PipelineJob // in the order they started
	WaitedFor  string        // the runner most of WaitS was spent on
	WaitedHost string
	Why        string // the largest reason for its length, in a sentence

	// What only GitLab knows; empty until it was asked.
	Source, Ref, SHA, Title string
	By                      string // who started it
	MR                      *gitlab.MR
	Next                    *gitlab.Job // while InLine: the job no runner took yet
}

// ActiveS is the pipeline's length without the stretches in which nothing was asked of a runner.
func (p Pipeline) ActiveS() float64 { return p.RunS + p.WaitS }

// Pipelines groups the jobs that ended in the window by pipeline, newest end first. A job of an older runner that
// logged no pipeline id belongs to none and is left out.
func Pipelines(hs []HostData, now time.Time, window time.Duration) []Pipeline {
	type key struct {
		project int64
		id      int64
	}
	by := map[key]*Pipeline{}
	of := func(project, id int64, path string) *Pipeline {
		p := by[key{project, id}]
		if p == nil {
			p = &Pipeline{ID: id, ProjectID: project, Project: projKey(project, path), WaitKnown: true}
			by[key{project, id}] = p
		}
		return p
	}
	for _, h := range hs {
		for _, j := range h.Jobs {
			if j.PipelineID <= 0 || now.Sub(j.Time) > window || j.Time.After(now.Add(time.Minute)) {
				continue
			}
			p := of(j.ProjectID, j.PipelineID, j.Project)
			p.WaitKnown = p.WaitKnown && j.QueueKnown
			p.Jobs = append(p.Jobs, PipelineJob{ID: j.ID, Host: h.Name, Runner: runnerLabel(j), Status: j.Status, FailureReason: j.FailureReason,
				Queued: j.Queued(), Start: j.Start(), End: j.Time, WaitS: j.QueueS, RunS: j.DurationS, WaitKnown: j.QueueKnown, QueueSize: j.QueueSize})
		}
		for _, t := range h.running() {
			if t.PipelineID <= 0 || t.Time.After(now) {
				continue
			}
			p := of(t.ProjectID, t.PipelineID, t.Project)
			p.Running = true
			p.Jobs = append(p.Jobs, PipelineJob{ID: t.ID, Host: h.Name, Runner: runnerLabel(asJob(t)), Status: StatusRunning,
				Queued: t.Time.Add(-time.Duration(t.QueueS * float64(time.Second))), Start: t.Time, End: now, WaitS: t.QueueS, RunS: now.Sub(t.Time).Seconds(), WaitKnown: true, QueueSize: t.QueueSize})
		}
	}
	out := make([]Pipeline, 0, len(by))
	for _, p := range by {
		p.finish()
		p.Status = p.result()
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].End.Equal(out[j].End) {
			return out[i].End.After(out[j].End)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// finish walks the pipeline's clock from one queue, start or end to the next and books every stretch as running,
// waiting or idle.
func (p *Pipeline) finish() {
	sort.Slice(p.Jobs, func(i, j int) bool {
		if !p.Jobs[i].Start.Equal(p.Jobs[j].Start) {
			return p.Jobs[i].Start.Before(p.Jobs[j].Start)
		}
		return p.Jobs[i].ID < p.Jobs[j].ID
	})
	var ticks []time.Time
	for _, j := range p.Jobs {
		ticks = append(ticks, j.Queued, j.Start, j.End)
	}
	sort.Slice(ticks, func(i, j int) bool { return ticks[i].Before(ticks[j]) })
	p.Start, p.End = ticks[0], ticks[len(ticks)-1]
	type rkey struct{ runner, host string }
	waited := map[rkey]float64{}
	for i := 1; i < len(ticks); i++ {
		a, b := ticks[i-1], ticks[i]
		s := b.Sub(a).Seconds()
		if s <= 0 {
			continue
		}
		kind := SegIdle
		var first *PipelineJob // of the jobs waiting, the one that got a runner first ended the wait
		for k := range p.Jobs {
			j := &p.Jobs[k]
			if !j.Start.After(a) && !j.End.Before(b) {
				kind = SegRun
				break
			}
			if first == nil && !j.Queued.After(a) && !j.Start.Before(b) {
				kind, first = SegWait, j
			}
		}
		switch kind {
		case SegRun:
			p.RunS += s
		case SegWait:
			p.WaitS += s
			waited[rkey{first.Runner, first.Host}] += s
		case SegIdle:
			p.IdleS += s
		}
		if n := len(p.Segs); n > 0 && p.Segs[n-1].Kind == kind {
			p.Segs[n-1].S += s
		} else {
			p.Segs = append(p.Segs, Seg{kind, s})
		}
	}
	var most float64
	for k, s := range waited {
		if s > most || s == most && k.runner < p.WaitedFor {
			most, p.WaitedFor, p.WaitedHost = s, k.runner, k.host
		}
	}
	p.Why = p.why()
}

// Shares of a pipeline's active time from which one thing is named as the reason for its length.
const (
	mostlyWaiting = 0.5
	oneLongJob    = 0.6
	worthNamingS  = 10 // under this a wait is not a reason for anything
)

func (p Pipeline) why() string {
	active := p.ActiveS()
	if p.WaitS >= worthNamingS && p.WaitS >= mostlyWaiting*active {
		return fmt.Sprintf("Waited %s of %s for %s", Secs(p.WaitS), Secs(active), p.WaitedFor)
	}
	long := p.Jobs[0]
	for _, j := range p.Jobs {
		if j.RunS > long.RunS {
			long = j
		}
	}
	wait := ""
	if p.WaitS >= worthNamingS {
		wait = fmt.Sprintf(", waited %s", Secs(p.WaitS))
	}
	if len(p.Jobs) > 1 && long.RunS >= oneLongJob*active {
		return fmt.Sprintf("One job ran %s of %s on %s%s", Secs(long.RunS), Secs(active), long.Runner, wait)
	}
	return fmt.Sprintf("Ran %s%s", Secs(p.RunS), wait)
}

// WeekHours is how far back the hourly views go.
const WeekHours = 7 * 24

// Hour0 is the first of the WeekHours hours that end with the running one.
func Hour0(now time.Time) time.Time {
	return now.UTC().Truncate(time.Hour).Add(-(WeekHours - 1) * time.Hour)
}

// ActivityHour is what all jobs together did in one hour. A job that spans hours is split between them.
type ActivityHour struct {
	WaitS, RunS float64
	Jobs        int // that started in it
}

// Activity books the waiting and running time of every job into the hours of the week, oldest first.
func Activity(hs []HostData, now time.Time) []ActivityHour {
	out := make([]ActivityHour, WeekHours)
	hour0 := Hour0(now)
	book := func(from, to time.Time, add func(*ActivityHour, float64)) {
		if from.Before(hour0) {
			from = hour0
		}
		for from.Before(to) {
			i := int(from.Sub(hour0) / time.Hour)
			if i >= WeekHours {
				return
			}
			end := hour0.Add(time.Duration(i+1) * time.Hour)
			if to.Before(end) {
				end = to
			}
			add(&out[i], end.Sub(from).Seconds())
			from = end
		}
	}
	started := func(t time.Time) {
		if d := t.Sub(hour0); d >= 0 && d < WeekHours*time.Hour {
			out[d/time.Hour].Jobs++
		}
	}
	for _, h := range hs {
		for _, j := range h.Jobs {
			book(j.Queued(), j.Start(), func(a *ActivityHour, s float64) { a.WaitS += s })
			book(j.Start(), j.Time, func(a *ActivityHour, s float64) { a.RunS += s })
			started(j.Start())
		}
		for _, t := range h.running() {
			book(t.Time.Add(-time.Duration(t.QueueS*float64(time.Second))), t.Time, func(a *ActivityHour, s float64) { a.WaitS += s })
			book(t.Time, now, func(a *ActivityHour, s float64) { a.RunS += s })
			started(t.Time)
		}
	}
	return out
}

// QueueHour is one hour of one runner's queue.
type QueueHour struct {
	Jobs int     // jobs it took in this hour whose wait is known
	P90S float64 // their p90 wait
}

// RunnerQueue is how long jobs waited for one runner.
type RunnerQueue struct {
	Runner, Host string
	Jobs, Known  int     // jobs it finished, and those whose wait is known
	P50S, P90S   float64 // wait
	TotalS       float64
	Slots, Limit int         // jobs its host, and it alone, run at once (0: not known, no limit)
	Peak         int         // most jobs it was seen running at the same time
	Hours        []QueueHour // oldest first, WeekHours of them, the last one is running
}

// ProjectQueue is how long one project's jobs waited, on every runner together.
type ProjectQueue struct {
	Project      string
	ProjectID    int64
	Jobs, Known  int
	P50S, P90S   float64
	TotalS       float64
	Runner, Host string // where most of it was spent
}

// Queue sums up the waits of the window, the longest total wait first: per runner, and per project.
func Queue(hs []HostData, now time.Time, window time.Duration) ([]RunnerQueue, []ProjectQueue) {
	type rkey struct{ runner, host string }
	type racc struct {
		q     RunnerQueue
		waits []float64
		hours [WeekHours][]float64
		spans [][2]time.Time
	}
	type pacc struct {
		q     ProjectQueue
		waits []float64
		by    map[rkey]float64
	}
	rs, ps := map[rkey]*racc{}, map[string]*pacc{}
	hour0 := Hour0(now)
	for _, h := range hs {
		slots := h.SlotsOf()
		for _, j := range h.Jobs {
			if now.Sub(j.Time) > window {
				continue
			}
			rk := rkey{runnerLabel(j), h.Name}
			r := rs[rk]
			if r == nil {
				r = &racc{q: RunnerQueue{Runner: rk.runner, Host: rk.host, Slots: slots}}
				if h.Snap != nil {
					r.q.Limit = h.Snap.Runner.LimitOf(rk.runner)
				}
				rs[rk] = r
			}
			pk := projKey(j.ProjectID, j.Project)
			p := ps[pk]
			if p == nil {
				p = &pacc{q: ProjectQueue{Project: pk, ProjectID: j.ProjectID}, by: map[rkey]float64{}}
				ps[pk] = p
			}
			r.q.Jobs++
			p.q.Jobs++
			r.spans = append(r.spans, [2]time.Time{j.Start(), j.Time})
			if !j.QueueKnown {
				continue
			}
			r.waits, p.waits = append(r.waits, j.QueueS), append(p.waits, j.QueueS)
			r.q.TotalS += j.QueueS
			p.q.TotalS += j.QueueS
			p.by[rk] += j.QueueS
			if d := j.Start().Sub(hour0); d >= 0 {
				if i := int(d / time.Hour); i < WeekHours {
					r.hours[i] = append(r.hours[i], j.QueueS)
				}
			}
		}
	}
	var runners []RunnerQueue
	for _, r := range rs {
		r.q.Known = len(r.waits)
		r.q.P50S, r.q.P90S = percentiles(r.waits)
		r.q.Peak = peak(r.spans)
		r.q.Hours = make([]QueueHour, WeekHours)
		for i, w := range r.hours {
			_, p90 := percentiles(w)
			r.q.Hours[i] = QueueHour{Jobs: len(w), P90S: p90}
		}
		runners = append(runners, r.q)
	}
	sort.Slice(runners, func(i, j int) bool {
		a, b := runners[i], runners[j]
		if a.TotalS != b.TotalS {
			return a.TotalS > b.TotalS
		}
		if a.Runner != b.Runner {
			return a.Runner < b.Runner
		}
		return a.Host < b.Host
	})
	var projects []ProjectQueue
	for _, p := range ps {
		p.q.Known = len(p.waits)
		p.q.P50S, p.q.P90S = percentiles(p.waits)
		most := -1.0
		for k, s := range p.by {
			if s > most || s == most && (k.runner < p.q.Runner || k.runner == p.q.Runner && k.host < p.q.Host) {
				most, p.q.Runner, p.q.Host = s, k.runner, k.host
			}
		}
		projects = append(projects, p.q)
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].TotalS != projects[j].TotalS {
			return projects[i].TotalS > projects[j].TotalS
		}
		return projects[i].Project < projects[j].Project
	})
	return runners, projects
}

func percentiles(xs []float64) (p50, p90 float64) {
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	p50, _ = Percentile(sorted, 50)
	p90, _ = Percentile(sorted, 90)
	return p50, p90
}

// peak is the largest number of spans that overlap. A job that starts the moment another ends does not overlap it.
func peak(spans [][2]time.Time) int {
	type edge struct {
		t time.Time
		d int
	}
	es := make([]edge, 0, 2*len(spans))
	for _, s := range spans {
		es = append(es, edge{s[0], 1}, edge{s[1], -1})
	}
	sort.Slice(es, func(i, j int) bool {
		if !es[i].t.Equal(es[j].t) {
			return es[i].t.Before(es[j].t)
		}
		return es[i].d < es[j].d
	})
	n, top := 0, 0
	for _, e := range es {
		n += e.d
		top = max(top, n)
	}
	return top
}
