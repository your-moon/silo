package db

import (
	"sort"
	"time"

	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

// EvictInput is what the template eviction decides from.
type EvictInput struct {
	Templates    []Row // rows with Meta.Kind == "template"
	RAMCap       int64 // the tmpfs size
	RAMUsed      int64 // bytes of every silo database (templates, leases, builds)
	MaxTemplates int   // 0 or less = no count limit, only RAM evicts
	Now          time.Time
	Protect      time.Duration // a template used or built this recently is never taken
}

// RAM thresholds: eviction starts above HighWater of the tmpfs and stops at LowWater, so a full engine does
// not evict one template per lease.
const (
	HighWater = 0.90
	LowWater  = 0.75
)

// DefaultProtect keeps a template that was just built or leased.
const DefaultProtect = 2 * time.Minute

// ChooseEvictions names the templates to drop, in order. The ranking is Silo's own (plan.Rank: orphans
// first, then idle time per unit of refill cost, a template being an item of kind db-template whose refill
// cost is the same for all), so the idlest template goes first. Two things make it evict: more templates than
// max_templates (as many as the excess; no such limit when it is 0 or less), and RAM above HighWater (until the bytes of LowWater are free).
func ChooseEvictions(in EvictInput) []string {
	var cands []plan.Candidate
	for _, r := range in.Templates {
		if r.Meta == nil {
			continue
		}
		last := r.Meta.LastLease
		if last.IsZero() {
			last = r.Meta.Created
		}
		if in.Protect > 0 && in.Now.Sub(last) < in.Protect {
			continue
		}
		it := scan.Item{ID: "db:" + r.Name, Name: r.Name, Kind: scan.KindDBTemplate, Owner: r.Meta.Project, Size: r.Size, LastUsed: last}
		cands = append(cands, plan.Candidate{Item: it, Reclaim: r.Size})
	}
	if len(cands) == 0 {
		return nil
	}
	plan.Rank(cands, nil, in.Now, func(string) float64 { return 1 })
	var out []string
	taken := map[string]bool{}
	var freed int64
	take := func(c plan.Candidate) {
		if !taken[c.Item.Name] {
			taken[c.Item.Name] = true
			out = append(out, c.Item.Name)
			freed += c.Reclaim
		}
	}
	if in.MaxTemplates > 0 {
		for i := 0; i < len(in.Templates)-in.MaxTemplates && i < len(cands); i++ {
			take(cands[i])
		}
	}
	if in.RAMCap > 0 && float64(in.RAMUsed-freed) > HighWater*float64(in.RAMCap) {
		need := (in.RAMUsed - freed) - int64(LowWater*float64(in.RAMCap))
		var rest []plan.Candidate
		for _, c := range cands {
			if !taken[c.Item.Name] {
				rest = append(rest, c)
			}
		}
		picked, _ := plan.Pick(rest, need)
		for _, c := range picked {
			take(c)
		}
	}
	return out
}

// ExpiredLeases names the leases whose TTL is over, oldest first.
func ExpiredLeases(rows []Row, now time.Time) []string {
	var exp []Row
	for _, r := range rows {
		if r.Meta != nil && r.Meta.Kind == "lease" && !r.Meta.Expires.After(now) {
			exp = append(exp, r)
		}
	}
	sort.Slice(exp, func(i, j int) bool { return exp[i].Meta.Expires.Before(exp[j].Meta.Expires) })
	out := make([]string, len(exp))
	for i, r := range exp {
		out[i] = r.Name
	}
	return out
}
