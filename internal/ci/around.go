package ci

import (
	"sort"
	"time"
)

// Neighbour is another pipeline that shared a host's line with one: it held slots while that one waited, or waited
// while that one held them.
type Neighbour struct {
	ProjectID, PipelineID int64
	Project               string
	Jobs                  int     // how many of its jobs did
	S                     float64 // for how long, a second counted once however many of its jobs did
}

type stretch struct{ from, to time.Time }

// union joins stretches that touch, in time order.
func union(in []stretch) []stretch {
	sort.Slice(in, func(i, j int) bool { return in[i].from.Before(in[j].from) })
	var out []stretch
	for _, s := range in {
		if n := len(out); n > 0 && !s.from.After(out[n-1].to) {
			if s.to.After(out[n-1].to) {
				out[n-1].to = s.to
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

func seconds(in []stretch) float64 {
	var d time.Duration
	for _, s := range in {
		d += s.to.Sub(s.from)
	}
	return d.Seconds()
}

// within is the part of one stretch that lies in others.
func within(from, to time.Time, others []stretch) []stretch {
	var out []stretch
	for _, o := range others {
		a, b := from, to
		if o.from.After(a) {
			a = o.from
		}
		if o.to.Before(b) {
			b = o.to
		}
		if b.After(a) {
			out = append(out, stretch{a, b})
		}
	}
	return out
}

// Around says who was in line with p on the hosts it ran on: the pipelines that held slots while its jobs waited, and
// the ones whose jobs waited while its own held slots, the longest first. A job is known only once a runner took it,
// so for a pipeline that still runs more may stand behind it. Shorter than a handover is not worth a name.
func Around(p Pipeline, hd []HostData, now time.Time) (ahead, behind []Neighbour) {
	type side struct {
		Neighbour
		at []stretch
	}
	type id struct{ project, pipeline, job int64 }
	add := func(to map[id]*side, s span, at []stretch) {
		if len(at) == 0 {
			return
		}
		k := id{s.ProjectID, s.PipelineID, 0}
		if s.PipelineID == 0 {
			k.job = s.ID // an old runner names no pipeline: the job stands for itself
		}
		if to[k] == nil {
			to[k] = &side{Neighbour: Neighbour{ProjectID: s.ProjectID, PipelineID: s.PipelineID, Project: s.Project}}
		}
		to[k].Jobs++
		to[k].at = append(to[k].at, at...)
	}
	before, after := map[id]*side{}, map[id]*side{}
	for _, h := range hd {
		var waits, runs []stretch
		for _, j := range p.Jobs {
			if j.Host != h.Name {
				continue
			}
			runs = append(runs, stretch{j.Start, j.End})
			if j.WaitKnown && j.Start.After(j.Queued) {
				waits = append(waits, stretch{j.Queued, j.Start})
			}
		}
		if len(runs) == 0 {
			continue
		}
		waits, runs = union(waits), union(runs)
		for _, s := range h.spans(now) {
			if s.ProjectID == p.ProjectID && s.PipelineID == p.ID {
				continue
			}
			add(before, s, within(s.from, s.to, waits))
			if !s.queued.IsZero() {
				add(after, s, within(s.queued, s.from, runs))
			}
		}
	}
	list := func(of map[id]*side) []Neighbour {
		var out []Neighbour
		for _, s := range of {
			if s.S = seconds(union(s.at)); s.S >= handover {
				out = append(out, s.Neighbour)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].S != out[j].S {
				return out[i].S > out[j].S
			}
			return out[i].PipelineID < out[j].PipelineID
		})
		return out
	}
	return list(before), list(after)
}
