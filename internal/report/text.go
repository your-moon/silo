package report

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/units"
)

// View is a snapshot with the baselines growth is measured against.
type View struct {
	Snap *scan.Snapshot
	Prev *scan.Snapshot
	Week *scan.Snapshot
}

func NewView(snap *scan.Snapshot, history []*scan.Snapshot) View {
	p, w := state.Baselines(snap, history)
	return View{snap, p, w}
}

func (v View) Growth(it scan.Item) state.Growth { return state.ItemGrowth(it, v.Prev, v.Week) }

func FmtChange(c state.Change) string {
	switch {
	case !c.Known:
		return "-"
	case c.New:
		return "new " + units.Human(c.Delta)
	case c.Delta == 0:
		return "0"
	}
	return units.Signed(c.Delta)
}

// sizeText is the size, with "as of <age>" when it was carried over from an
// earlier scan and the reason when a due walk was skipped.
func sizeText(it scan.Item, now time.Time) string {
	if it.Unmeasured {
		return "unknown (" + it.StaleReason + ")"
	}
	s := units.Human(it.Size)
	if strings.HasPrefix(it.StaleReason, "walk cut") {
		return ">=" + s + " (" + it.StaleReason + ")"
	}
	if !it.Reused {
		return s
	}
	s += " as of " + plan.Age(now.Sub(it.MeasuredAt)) + " ago"
	if it.StaleReason != "" {
		s += " (" + it.StaleReason + ")"
	}
	return s
}

func ageOf(it scan.Item, now time.Time) string {
	if it.Kind == scan.KindDir && it.InUse {
		return "in use (mounted by a running container)"
	}
	if it.LastUsed.IsZero() {
		return "unknown"
	}
	s := plan.Age(now.Sub(it.LastUsed))
	if it.LastUsedSrc == "first-seen" {
		return ">=" + s + " (first seen)"
	}
	if it.NoAtime {
		return s + " (last use unknown: noatime, this is the last write)"
	}
	return s
}

func (v View) ItemsOn(mount string) []scan.Item {
	var items []scan.Item
	for _, it := range v.Snap.Items {
		if it.Mount == mount {
			items = append(items, it)
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Size > items[j].Size })
	return items
}

// Collapse merges the picked BuildKit records of one builder into a single
// row: dozens of 8 KiB records are noise, one prune command covers them.
func Collapse(picked []plan.Candidate, now time.Time) []plan.Candidate {
	var out []plan.Candidate
	merged := map[string]int{}
	for _, c := range picked {
		if c.Item.Kind != scan.KindBuildCache {
			out = append(out, c)
			continue
		}
		i, ok := merged[c.Item.Builder]
		if !ok {
			merged[c.Item.Builder] = len(out)
			m := c
			m.Item.Name, m.Item.Files = "", 1
			m.Item.LastUsed = c.Item.LastUsed
			out = append(out, m)
			continue
		}
		m := &out[i]
		m.Item.Files++
		m.Reclaim += c.Reclaim
		m.CostBytes += c.CostBytes
		if c.Item.LastUsed.Before(m.Item.LastUsed) {
			m.Item.LastUsed = c.Item.LastUsed
		}
	}
	for _, i := range merged {
		m := &out[i]
		m.Item.Name = fmt.Sprintf("BuildKit cache: %d records", m.Item.Files)
		m.Item.Size = m.Reclaim
		if m.CostBytes == 0 {
			m.Cost = "none (never reused)"
		} else {
			m.Cost = fmt.Sprintf("next builds rebuild these layers cold (%s)", units.Human(m.CostBytes))
		}
	}
	return out
}

func ScanText(w io.Writer, v View, top int) {
	now := v.Snap.Time
	fmt.Fprintf(w, "host %s, scan %s\n", v.Snap.Host, now.Local().Format("2006-01-02 15:04"))
	if v.Snap.Partial {
		fmt.Fprintln(w, "PARTIAL snapshot: a collector failed or could not read everything (see warnings); sizes are lower bounds")
	}
	if v.Prev == nil {
		fmt.Fprintln(w, "no earlier scan: growth columns fill in from the second scan")
	}
	for _, d := range v.Snap.Disks {
		items := v.ItemsOn(d.Mount)
		if len(items) == 0 && d.UsedPct() < 50 {
			continue
		}
		delta, ok := state.DiskDelta(d, v.Prev)
		dd := ""
		if ok {
			dd = ", " + units.Signed(delta) + " since previous scan"
		}
		fmt.Fprintf(w, "\n%s (%s)  %s used of %s, %s free, %.0f%%%s\n", d.Mount, d.FS,
			units.Human(d.Used), units.Human(d.Size), units.Human(d.Free), d.UsedPct(), dd)
		if len(items) == 0 {
			continue
		}
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ITEM\tKIND\tOWNER\tSIZE\tLAST USED\tVS PREV\tVS 7D")
		var rest, restN int64
		for i, it := range items {
			if top > 0 && i >= top {
				rest += it.Size
				restN++
				continue
			}
			g := v.Growth(it)
			owner := it.Owner
			if owner == scan.OwnerUnknown {
				owner = "unknown!"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", trunc(it.Name, 58)+partial(it), kindLabel(it), owner,
				sizeText(it, now), ageOf(it, now), FmtChange(g.VsPrev), FmtChange(g.Vs7d))
		}
		tw.Flush()
		if restN > 0 {
			fmt.Fprintf(w, "... %d more items, %s\n", restN, units.Human(rest))
		}
	}
	for _, s := range v.Snap.Warns {
		fmt.Fprintln(w, "warning:", s)
	}
}

func kindLabel(it scan.Item) string {
	if it.Kind == scan.KindDir && it.Sub != "" {
		return "dir/" + it.Sub
	}
	return it.Kind
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

func PlanText(w io.Writer, p plan.Plan, now time.Time) {
	if p.Partial {
		fmt.Fprintln(w, "PARTIAL snapshot: a collector failed, so the plan may miss candidates; run scan again after fixing the warnings")
	}
	for _, dp := range p.Disks {
		d := dp.Disk
		fmt.Fprintf(w, "\n%s: %.0f%% used (%s of %s), %s free", d.Mount, d.UsedPct(), units.Human(d.Used), units.Human(d.Size), units.Human(d.Free))
		if dp.Headroom != nil {
			fmt.Fprintf(w, ", %s", KeepsText(*dp.Headroom))
		}
		if dp.TargetPct > 0 {
			fmt.Fprintf(w, ", hard cap %.0f%% used", dp.TargetPct)
		}
		fmt.Fprintln(w)
		if !dp.Over {
			fmt.Fprintln(w, "  above its headroom, nothing to do")
			continue
		}
		fmt.Fprintf(w, "  need to free %s\n", units.Human(dp.Need))
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  #\tRECLAIM\tWOULD EVICT\tOWNER\tWHY THIS ONE\tCOST TO NEXT BUILD")
		for i, c := range Collapse(dp.Picked, now) {
			why := c.Why
			if why == "" {
				why = ageOf(c.Item, now)
			}
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%s\n", i+1, units.Human(c.Reclaim), trunc(c.Title(), 60), c.Item.Owner, why, c.Cost)
		}
		tw.Flush()
		fmt.Fprintf(w, "  total %s, projected %.0f%% used\n", units.Human(dp.Reclaim), dp.ProjectedPct)
		if !dp.Reachable {
			fmt.Fprintf(w, "  TARGET NOT REACHABLE without touching protected items: %s short.\n", units.Human(dp.Gap))
		}
		if len(dp.Protected) > 0 {
			var sum int64
			reasons := map[string]int64{}
			for _, e := range dp.Protected {
				sum += e.Item.Size
				reasons[reasonKey(e.Reason)] += e.Item.Size
			}
			fmt.Fprintf(w, "  protected: %d items, %s (", len(dp.Protected), units.Human(sum))
			var parts []string
			for r, n := range reasons {
				parts = append(parts, r+" "+units.Human(n))
			}
			sort.Strings(parts)
			fmt.Fprintf(w, "%s)\n", strings.Join(parts, "; "))
			for i, e := range dp.Protected {
				if i >= 5 {
					break
				}
				fmt.Fprintf(w, "    %s  %s  %s\n", units.Human(e.Item.Size), trunc(e.Item.Name, 50), e.Reason)
			}
		}
		if len(dp.Picked) > 0 {
			fmt.Fprintln(w, "\n  # silo apply (dry run) shows this against a fresh scan; sudo silo apply --yes does it")
		}
	}
	for _, bp := range p.Budgets {
		fmt.Fprintf(w, "\nbudget: %s holds %s, budget %s: free %s\n", bp.Owner, units.Human(bp.Total), units.Human(bp.Max), units.Human(bp.Need))
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  #\tRECLAIM\tWOULD EVICT\tLAST USED\tCOST TO NEXT BUILD")
		for i, c := range Collapse(bp.Picked, now) {
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\n", i+1, units.Human(c.Reclaim), trunc(c.Title(), 60), ageOf(c.Item, now), c.Cost)
		}
		tw.Flush()
		fmt.Fprintf(w, "  total %s\n", units.Human(bp.Reclaim))
		if !bp.Reachable {
			fmt.Fprintf(w, "  NOT REACHABLE without touching protected items: %s short.\n", units.Human(bp.Gap))
		}
		if len(bp.Picked) > 0 {
			fmt.Fprintln(w, "  # silo apply --budgets (dry run) shows this; sudo silo apply --budgets --yes does it")
		}
	}
	if len(p.Unassigned) > 0 {
		var sum int64
		for _, e := range p.Unassigned {
			sum += e.Item.Size
		}
		fmt.Fprintf(w, "\n%d items (%s) have no known disk and are never proposed.\n", len(p.Unassigned), units.Human(sum))
	}
}

func reasonKey(r string) string {
	if i := strings.Index(r, " ago"); i > 0 {
		return "recent"
	}
	if i := strings.Index(r, " ("); i > 0 {
		return r[:i]
	}
	return r
}

func partial(it scan.Item) string {
	if it.Partial {
		return " (partial: unreadable)"
	}
	return ""
}

// OwnersText prints each owner's total on the host against its budget.
func OwnersText(w io.Writer, st []budget.Status) {
	if len(st) == 0 {
		return
	}
	fmt.Fprintln(w, "\nowners on this host")
	tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "OWNER\tTOTAL\tBUDGET\t")
	for _, s := range st {
		max, flag := "-", ""
		if s.HasMax {
			max = units.Human(s.Max)
			if !s.Enforced {
				max += " (not enforced)"
			}
		}
		switch {
		case s.Over > 0 && s.Enforced:
			flag = "OVER by " + units.Human(s.Over)
		case s.Over > 0:
			flag = "above budget (not enforced)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Owner, units.Human(s.Total), max, flag)
	}
	tw.Flush()
}
