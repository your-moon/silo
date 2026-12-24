package ci

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
)

// This file puts the pipelines of one change together. A merge request runs a pipeline for every push and one more
// after the merge; to the developer who waits for them they are one thing. Only what GitLab says joins two pipelines:
// without it each stands alone.

// result adds the jobs' own results up.
func (p *Pipeline) result() string {
	if p.Running {
		return Going
	}
	// A retried job counts by its last run: Jobs are in the order they started.
	last := map[string]PipelineJob{}
	for _, j := range p.Jobs {
		k := j.Name
		if k == "" {
			k = fmt.Sprint("#", j.ID)
		}
		last[k] = j
	}
	out := Passed
	for _, j := range last {
		switch {
		case j.Failed() && !j.Allowed:
			return Failed
		case j.Canceled():
			out = Canceled
		case j.Failed() && out == Passed:
			out = Warned
		}
	}
	return out
}

// Tell adds what GitLab says to what the runners logged.
func (p *Pipeline) Tell(i gitlab.Info) {
	p.Source, p.Ref, p.SHA, p.Title, p.MR = i.Source, i.Ref, i.SHA, i.Title, i.MR
	for k := range p.Jobs {
		if g, ok := i.Jobs[p.Jobs[k].ID]; ok {
			p.Jobs[k].Name, p.Jobs[k].Stage, p.Jobs[k].Allowed = g.Name, g.Stage, g.Allowed
		}
	}
	p.Status = p.result()
	if p.Running || p.End.After(i.At) {
		return // GitLab was asked before the last job ended
	}
	switch i.Status {
	case "success":
		if p.Status != Warned {
			p.Status = Passed
		}
	case "failed":
		p.Status = Failed
	case "canceled", "canceling", "skipped":
		p.Status = Canceled
	case "manual":
		p.Status = Blocked
	case "":
	default:
		p.Status = Going // it runs where Silo does not look, unless its jobs say they wait
		var next *gitlab.Job
		var first int64
		for id, j := range i.Jobs {
			if j.Status == "running" {
				return
			}
			if j.Status == "pending" && (next == nil || id < first) {
				next, first = &j, id
			}
		}
		if next != nil {
			p.Status, p.Next = InLine, next
		}
	}
}

// Twice is one commit that ran in several pipelines at the same time.
type Twice struct {
	SHA       string
	Pipelines []int64  // in the order they started
	Jobs      []string // that ran in more than one of them
	S         float64  // slot time of the copies: what one pipeline alone would not have used
}

// Change is the pipelines of one merge request, or of one commit that belongs to none.
type Change struct {
	Key       string
	Project   string
	ProjectID int64
	Title     string
	MR        *gitlab.MR
	Pipelines []Pipeline // oldest first
	All       Pipeline   // every job of them on one clock: its times count an hour once, whoever ran in it
	WaitS     float64    // time in which at least one of them only waited, counted once
	Status    string
	Twice     []Twice
}

// alone tells whether p has nothing to do with the last change to its commit: a nightly run, for example.
func (p Pipeline) alone() bool { return p.SHA == "" || p.Source == "schedule" }

// Changes groups pipelines, newest end first.
func Changes(ps []Pipeline) []Change {
	commit := func(p Pipeline) string { return fmt.Sprintf("%d/%s", p.ProjectID, p.SHA) }
	mrOf := map[string]*gitlab.MR{} // the push pipeline of a commit may have been asked about before its merge request existed
	for _, p := range ps {
		if p.MR != nil && !p.alone() && mrOf[commit(p)] == nil {
			mrOf[commit(p)] = p.MR
		}
	}
	by := map[string]*Change{}
	for _, p := range ps {
		mr := p.MR
		key := fmt.Sprintf("p%d-%d", p.ProjectID, p.ID)
		if p.Source == "schedule" {
			mr = nil
		} else if !p.alone() {
			key = fmt.Sprintf("c%d-%s", p.ProjectID, p.SHA)
			if mr == nil {
				mr = mrOf[commit(p)]
			}
		}
		if mr != nil {
			key = fmt.Sprintf("m%d-%d", p.ProjectID, mr.IID)
		}
		c := by[key]
		if c == nil {
			c = &Change{Key: key, Project: p.Project, ProjectID: p.ProjectID}
			by[key] = c
		}
		if mr != nil && (c.MR == nil || len(c.Pipelines) == 0) {
			c.MR = mr
		}
		c.Pipelines = append(c.Pipelines, p)
	}
	out := make([]Change, 0, len(by))
	for _, c := range by {
		c.finish()
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].All.End.Equal(out[j].All.End) {
			return out[i].All.End.After(out[j].All.End)
		}
		return out[i].All.ID > out[j].All.ID
	})
	return out
}

func (c *Change) finish() {
	sort.Slice(c.Pipelines, func(i, j int) bool {
		if a, b := c.Pipelines[i], c.Pipelines[j]; !a.Start.Equal(b.Start) {
			return a.Start.Before(b.Start)
		}
		return c.Pipelines[i].ID < c.Pipelines[j].ID
	})
	c.All = Pipeline{Project: c.Project, ProjectID: c.ProjectID, WaitKnown: true}
	for _, p := range c.Pipelines {
		c.All.ID = max(c.All.ID, p.ID)
		c.All.Running = c.All.Running || p.Running
		c.All.WaitKnown = c.All.WaitKnown && p.WaitKnown
		c.All.Jobs = append(c.All.Jobs, p.Jobs...)
		if p.Title != "" {
			c.Title = p.Title
		}
		c.Status = p.Status // the newest one speaks for the change
	}
	if c.All.finish(); c.All.Running {
		c.Status = Going
	}
	if c.MR != nil {
		c.Title = c.MR.Title
	}
	c.Twice = twice(c.Pipelines)
	c.WaitS = waited(c.Pipelines)
}

// waited is how long at least one of the pipelines stood in line with nothing of its own running. All.WaitS is less:
// it takes a wait for nothing while another pipeline of the change runs.
func waited(ps []Pipeline) float64 {
	type stretch struct{ from, to time.Time }
	var in []stretch
	for _, p := range ps {
		at := p.Start
		for _, g := range p.Segs {
			end := at.Add(time.Duration(g.S * float64(time.Second)))
			if g.Kind == SegWait {
				in = append(in, stretch{at, end})
			}
			at = end
		}
	}
	sort.Slice(in, func(i, j int) bool { return in[i].from.Before(in[j].from) })
	var sum time.Duration
	var upto time.Time
	for _, s := range in {
		if s.from.Before(upto) {
			s.from = upto
		}
		if s.to.After(s.from) {
			sum += s.to.Sub(s.from)
			upto = s.to
		}
	}
	return sum.Seconds()
}

// twice finds pipelines that ran the same jobs on the same commit while the other was still going. A pipeline started
// again after the first had ended was somebody's choice and is not one.
func twice(ps []Pipeline) []Twice {
	var out []Twice
	seen := map[string]bool{}
	for i, a := range ps {
		if a.alone() || seen[a.SHA] {
			continue
		}
		seen[a.SHA] = true
		same, end := []Pipeline{a}, a.End
		for _, b := range ps[i+1:] {
			if b.SHA == a.SHA && !b.alone() && b.Start.Before(end) {
				same = append(same, b)
				if b.End.After(end) {
					end = b.End
				}
			}
		}
		if len(same) < 2 {
			continue
		}
		t := Twice{SHA: a.SHA}
		runs := map[string][]float64{} // slot time by job name, one figure per pipeline that ran it
		for _, p := range same {
			t.Pipelines = append(t.Pipelines, p.ID)
			one := map[string]float64{}
			for _, j := range p.Jobs {
				if j.Name != "" {
					one[j.Name] += j.RunS
				}
			}
			for n, s := range one {
				runs[n] = append(runs[n], s)
			}
		}
		for n, s := range runs {
			if len(s) < 2 {
				continue
			}
			sort.Float64s(s)
			t.Jobs = append(t.Jobs, n)
			for _, x := range s[:len(s)-1] { // the longest run is the one that was needed
				t.S += x
			}
		}
		if len(t.Jobs) > 0 {
			sort.Strings(t.Jobs)
			out = append(out, t)
		}
	}
	return out
}

// Branch is the branch or tag a pipeline ran for, empty for a merge request's own ref.
func (p Pipeline) Branch() string {
	if strings.HasPrefix(p.Ref, "refs/") {
		return ""
	}
	return p.Ref
}

// Within tells whether one of p's jobs was queued or running between two times.
func (p Pipeline) Within(from, to time.Time) bool {
	for _, j := range p.Jobs {
		if j.Queued.Before(to) && j.End.After(from) {
			return true
		}
	}
	return false
}
