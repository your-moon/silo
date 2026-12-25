package ci

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/scan"
)

// This file adds up what CI wasted in the window and names what to change about it. Every figure is a sum over jobs,
// evictions or items on record; none is an estimate of what a change would save.

const (
	// A job is a candidate for a fast lane when it is short and stands in a long line.
	laneWaitS   = 60  // p90 wait of the runner, and of the job on it
	laneRunS    = 60  // the job's own p50
	laneRunP90S = 120 // and p90
	minLaneRuns = 5

	// MinUnowned is the smallest item without an owner worth a rule.
	MinUnowned = 250 << 20
)

// FastLane is a short job that stands in line for a busy runner.
type FastLane struct {
	Project      string
	ProjectID    int64
	Job          string
	Runner, Host string  // the busy runner it waited for most
	Runs         int     // on busy runners
	P50S, P90S   float64 // how long it runs, of the runs that passed
	WaitP50S     float64
	WaitP90S     float64
	WaitS        float64 // all its waits together
}

// QueueWaste is the time jobs stood in line.
type QueueWaste struct {
	TotalS float64
	Jobs   int          // whose wait is known
	Worst  *RunnerQueue // the runner most of it was spent on, nil when nothing waited
	Lanes  []FastLane   // the longest total wait first
}

// Flaky is a job that failed and passed on the same commit.
type Flaky struct {
	Project           string
	ProjectID         int64
	Job               string
	Flakes            int     // the failures
	Runs              int     // that passed or failed
	Rate              float64 // Flakes of Runs
	WastedS           float64 // runner time of the failures
	ExamplePipelineID int64   // the newest one it failed in
}

// Copies is one project's commits that ran in several pipelines at the same time.
type Copies struct {
	Project           string
	ProjectID         int64
	Commits           int
	S                 float64 // slot time of the copies, see Twice
	PushAndMR         bool    // for one commit both a push and a merge request started a pipeline
	ExamplePipelineID int64
}

// HostEvictions is what one host cleared.
type HostEvictions struct {
	Host      string
	Evictions int
	Bytes     int64
}

// ColdPair is a project on a host that keeps none of its cache, while a host of the same pool does.
type ColdPair struct {
	Project   string
	ProjectID int64
	Host      string
	Kinds     []string
}

// CacheWaste is what was cleared, is missing, or is kept more than once.
type CacheWaste struct {
	Evictions    int
	EvictedBytes int64
	Hosts        []HostEvictions // the most cleared first
	Cold         []ColdPair
	Copied       int   // caches that several hosts keep
	CopyBytes    int64 // bytes beyond the largest copy of each
}

// Unowned is an item no owner rule matches: cleanup leaves it alone however full the disk is.
type Unowned struct {
	Host, Kind, Name string
	Size             int64
	Match            string // a regular expression for an owner rule that takes it
}

// Insights is all of it.
type Insights struct {
	Named   bool // GitLab named some job of the window: without names there are no Lanes, Flaky or Copies
	Queue   QueueWaste
	Flaky   []Flaky
	FlakyS  float64
	Copies  []Copies
	CopiesS float64
	Cache   CacheWaste
	Unowned []Unowned // the largest first
}

// Wasted works out the insights. changes are the window's, told what GitLab said about a pipeline.
func Wasted(hs []HostData, changes []Change, told func(project, pipeline int64) gitlab.Info, now time.Time, window time.Duration, pools map[string][]string) Insights {
	js := Named(hs, told, now, window)
	in := Insights{Queue: queueWaste(hs, js, now, window), Cache: cacheWaste(hs, now, window, pools), Unowned: unowned(hs)}
	for _, j := range js {
		in.Named = in.Named || j.Name != ""
	}
	in.Flaky = flakyJobs(js)
	for _, f := range in.Flaky {
		in.FlakyS += f.WastedS
	}
	in.Copies = copies(changes)
	for _, c := range in.Copies {
		in.CopiesS += c.S
	}
	return in
}

func queueWaste(hs []HostData, js []NamedJob, now time.Time, window time.Duration) QueueWaste {
	var w QueueWaste
	type rkey struct{ runner, host string }
	busy := map[rkey]bool{}
	runners, _ := Queue(hs, now, window)
	for i, r := range runners {
		w.TotalS += r.TotalS
		w.Jobs += r.Known
		if i == 0 && r.TotalS > 0 { // the longest total is first
			w.Worst = &runners[i]
		}
		busy[rkey{r.Runner, r.Host}] = r.P90S >= laneWaitS
	}
	type key struct{ project, name string }
	type acc struct {
		lane        FastLane
		runs, waits []float64
		by          map[rkey]float64
	}
	by := map[key]*acc{}
	for _, j := range js {
		rk := rkey{runnerLabel(j.Job), j.Host}
		if j.Name == "" || !j.OK() || !busy[rk] {
			continue
		}
		k := key{j.Project, j.Name}
		a := by[k]
		if a == nil {
			a = &acc{lane: FastLane{Project: j.Project, ProjectID: j.ProjectID, Job: j.Name}, by: map[rkey]float64{}}
			by[k] = a
		}
		a.runs = append(a.runs, j.DurationS)
		if j.QueueKnown {
			a.waits = append(a.waits, j.QueueS)
			a.lane.WaitS += j.QueueS
			a.by[rk] += j.QueueS
		}
	}
	for _, a := range by {
		l := a.lane
		l.Runs = len(a.runs)
		l.P50S, l.P90S = percentiles(a.runs)
		l.WaitP50S, l.WaitP90S = percentiles(a.waits)
		if l.Runs < minLaneRuns || l.P50S > laneRunS || l.P90S > laneRunP90S || l.WaitP90S < laneWaitS {
			continue
		}
		most := -1.0
		for k, s := range a.by {
			if s > most || s == most && (k.runner < l.Runner || k.runner == l.Runner && k.host < l.Host) {
				most, l.Runner, l.Host = s, k.runner, k.host
			}
		}
		w.Lanes = append(w.Lanes, l)
	}
	sort.Slice(w.Lanes, func(i, j int) bool {
		a, b := w.Lanes[i], w.Lanes[j]
		if a.WaitS != b.WaitS {
			return a.WaitS > b.WaitS
		}
		return a.Project+" "+a.Job < b.Project+" "+b.Job
	})
	return w
}

func flakyJobs(js []NamedJob) []Flaky {
	type key struct{ project, name string }
	by := map[key]*Flaky{}
	newest := map[key]time.Time{}
	flaky := flakes(js)
	for i, j := range js {
		if j.Name == "" || !j.OK() && !j.Failed() {
			continue
		}
		k := key{j.Project, j.Name}
		f := by[k]
		if f == nil {
			f = &Flaky{Project: j.Project, ProjectID: j.ProjectID, Job: j.Name}
			by[k] = f
		}
		f.Runs++
		if !flaky[i] {
			continue
		}
		f.Flakes++
		f.WastedS += j.DurationS
		if f.ExamplePipelineID == 0 || j.Time.After(newest[k]) {
			f.ExamplePipelineID, newest[k] = j.PipelineID, j.Time
		}
	}
	var out []Flaky
	for _, f := range by {
		if f.Flakes > 0 {
			f.Rate = float64(f.Flakes) / float64(f.Runs)
			out = append(out, *f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.WastedS != b.WastedS {
			return a.WastedS > b.WastedS
		}
		return a.Project+" "+a.Job < b.Project+" "+b.Job
	})
	return out
}

func copies(changes []Change) []Copies {
	by := map[string]*Copies{}
	for _, c := range changes {
		source := map[int64]string{}
		for _, p := range c.Pipelines {
			source[p.ID] = p.Source
		}
		for _, t := range c.Twice {
			x := by[c.Project]
			if x == nil {
				x = &Copies{Project: c.Project, ProjectID: c.ProjectID}
				by[c.Project] = x
			}
			x.Commits++
			x.S += t.S
			push, mr := false, false
			for _, id := range t.Pipelines {
				push, mr = push || source[id] == "push", mr || source[id] == "merge_request_event"
				x.ExamplePipelineID = max(x.ExamplePipelineID, id)
			}
			x.PushAndMR = x.PushAndMR || push && mr
		}
	}
	var out []Copies
	for _, x := range by {
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].S != out[j].S {
			return out[i].S > out[j].S
		}
		return out[i].Project < out[j].Project
	})
	return out
}

func cacheWaste(hs []HostData, now time.Time, window time.Duration, pools map[string][]string) CacheWaste {
	var w CacheWaste
	for _, h := range hs {
		if h.Snap == nil {
			continue
		}
		e := HostEvictions{Host: h.Name}
		for _, x := range h.Snap.Evictions {
			if now.Sub(x.Time) <= window {
				e.Evictions++
				e.Bytes += x.Bytes
			}
		}
		if e.Evictions > 0 {
			w.Evictions += e.Evictions
			w.EvictedBytes += e.Bytes
			w.Hosts = append(w.Hosts, e)
		}
	}
	sort.SliceStable(w.Hosts, func(i, j int) bool { return w.Hosts[i].Bytes > w.Hosts[j].Bytes })
	for _, r := range Warmth(hs, now, window, pools) {
		at := map[string]int{}
		for _, c := range r.Cold {
			i, ok := at[c.Host]
			if !ok {
				i = len(w.Cold)
				at[c.Host] = i
				w.Cold = append(w.Cold, ColdPair{Project: r.Project, ProjectID: r.ProjectID, Host: c.Host})
			}
			w.Cold[i].Kinds = append(w.Cold[i].Kinds, c.Kind)
		}
	}
	for _, g := range Duplicates(hs) {
		if len(g.Hosts) > 1 {
			w.Copied++
			w.CopyBytes += g.Total - g.Hosts[0].Bytes // the largest copy is first
		}
	}
	return w
}

func unowned(hs []HostData) []Unowned {
	var out []Unowned
	for _, h := range hs {
		if h.Snap == nil {
			continue
		}
		for _, it := range h.Snap.Items {
			// What a shared mount shows is another host's disk, and listed there.
			if it.Owner != scan.OwnerUnknown || it.Size < MinUnowned || it.Unmeasured || it.Remote != "" {
				continue
			}
			out = append(out, Unowned{Host: h.Name, Kind: it.Kind, Name: it.Name, Size: it.Size, Match: ownerMatch(it)})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	return out
}

// ownerMatch is what an owner rule has to say to take the item, and still takes it after the next build: an image by
// its repository, whatever the tag, and what only has a made-up id by its kind.
func ownerMatch(it scan.Item) string {
	switch it.Kind {
	case scan.KindBuildCache:
		return "."
	case scan.KindImage:
		if strings.HasPrefix(it.Ref, "sha256:") {
			return "^sha256:"
		}
		if it.Ref == "" {
			break
		}
		repo, _, _ := strings.Cut(it.Ref, "@")
		if i := strings.LastIndexByte(repo, ':'); i > strings.LastIndexByte(repo, '/') {
			repo = repo[:i]
		}
		return "^" + regexp.QuoteMeta(repo) + "([:@]|$)"
	case scan.KindDir:
		if it.Path != "" {
			return "^" + regexp.QuoteMeta(it.Path) + "$"
		}
	}
	return "^" + regexp.QuoteMeta(it.Name) + "$"
}
