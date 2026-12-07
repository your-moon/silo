// Package budget compares per-owner cache totals with their budgets. Pure.
package budget

import (
	"sort"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

type Status struct {
	Owner  string
	Total  int64
	Max    int64 // 0 when the owner has no budget and no "*" default
	Over   int64 // bytes above Max, 0 when within
	HasMax bool
	// Enforced is the budget's own `enforce: true`. Over is always the plain difference; only an enforced
	// budget counts as over budget for ranking, alerts and the budget plan (OverBudget).
	Enforced bool
}

// Totals sums item sizes per owner across all disks of one host.
func Totals(snap *scan.Snapshot) map[string]int64 {
	t := map[string]int64{}
	for _, it := range snap.Items {
		if it.Size > 0 && it.Service == "" { // shared services count against no owner
			t[it.Owner] += it.Size
		}
	}
	return t
}

// FreshTotals is Totals for growth math: an owner appears only if the scan
// measured at least one of its items now. A snapshot whose sizes were all
// reused is not a new data point for that owner.
func FreshTotals(snap *scan.Snapshot) map[string]int64 {
	all := Totals(snap)
	fresh := map[string]bool{}
	for _, it := range snap.Items {
		if !it.Reused && it.Service == "" {
			fresh[it.Owner] = true
		}
	}
	for o := range all {
		if !fresh[o] {
			delete(all, o)
		}
	}
	return all
}

// Check lists every owner with its total, largest first. An owner is over
// budget when its total is strictly above its limit.
func Check(totals map[string]int64, budgets []config.Budget) []Status {
	var out []Status
	for owner, total := range totals {
		s := Status{Owner: owner, Total: total}
		if b, ok := config.BudgetFor(budgets, owner); ok {
			s.HasMax, s.Max, s.Enforced = true, b.Bytes, b.Enforce
			if total > b.Bytes {
				s.Over = total - b.Bytes
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Owner < out[j].Owner
	})
	return out
}

// OverBudget keeps the owners above an ENFORCED budget. An owner above a budget nobody enforces is shown on
// the page and nothing more: no rank tier, no alert, no budget plan.
func OverBudget(st []Status) []Status {
	var o []Status
	for _, s := range st {
		if s.Over > 0 && s.Enforced {
			o = append(o, s)
		}
	}
	return o
}
