// Package plan ranks cleanup candidates. It does no I/O and executes nothing.
package plan

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

type Keeper interface {
	Keeps(kind, name string) bool
}

type Options struct {
	// Headrooms is the free space each disk keeps (by mount). A disk with an
	// entry is acted on only while free < Keep. TargetPct is an optional hard cap
	// on used% on top (0 = off).
	Headrooms      map[string]Headroom
	Weight         func(class string) float64 // refill cost by class; default config.DefaultWeights
	RankBudgets    []config.Budget            // owners over these rank ahead of the rest (fairness under pressure)
	TargetPct      float64
	Disk           string
	ProtectRecent  time.Duration
	IncludeUnknown bool
	Now            time.Time
	Keep           Keeper
	Budgets        []config.Budget // when set, also propose over-budget owners' own items
	// Veto, when set, is asked last about every item; a non-empty answer protects
	// the item with that reason. apply uses it for what it may never touch, so a
	// measure-only item cannot use up a disk's reclaim target.
	Veto func(scan.Item) string
}

type Candidate struct {
	Item      scan.Item
	Cutoff    time.Duration // evict items: delete units idle at least this long; 0 = the whole item
	Why       string
	Tier      int
	Score     float64
	Reclaim   int64
	Cost      string
	CostBytes int64
	Orphan    bool
}

type Excluded struct {
	Item   scan.Item
	Reason string
}

type DiskPlan struct {
	Disk         scan.Disk
	TargetPct    float64
	Headroom     *Headroom // nil when the plan has none for this disk
	ServiceOnly  bool      // holds only shared services: their own cleanup keeps it, apply cannot
	Over         bool
	Need         int64 // bytes to free to reach the target; the part above MustBytes comes from idle data only
	Picked       []Candidate
	Reclaim      int64
	ProjectedPct float64
	Reachable    bool
	Gap          int64 // bytes still missing for the reserve when not reachable
	Protected    []Excluded
	Commands     []string
}

// BudgetPlan proposes an over-budget owner's own least recently used items
// until its total is back under its budget.
type BudgetPlan struct {
	Owner     string
	Total     int64 // after the disk plans' picks
	Max       int64
	Need      int64
	Picked    []Candidate
	Reclaim   int64
	Reachable bool
	Gap       int64
	Commands  []string
}

type Plan struct {
	Time       time.Time
	Budgets    []BudgetPlan
	Disks      []DiskPlan
	Unassigned []Excluded
	Partial    bool
}

func Build(snap *scan.Snapshot, o Options) Plan {
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	p := Plan{Time: snap.Time, Partial: snap.Partial}
	for _, d := range snap.Disks {
		if o.Disk != "" && d.Mount != o.Disk {
			continue
		}
		p.Disks = append(p.Disks, planDisk(snap, d, o))
	}
	for _, it := range snap.Items {
		if it.Mount == "" && it.Size > 0 {
			p.Unassigned = append(p.Unassigned, Excluded{it, "disk unknown"})
		}
	}
	if len(o.Budgets) > 0 {
		p.Budgets = planBudgets(snap, p.Disks, o)
	}
	return p
}

// IsServiceOnlyMount reports whether everything measured on the mount belongs to shared services, and there is at
// least one. Such a mount is kept in bounds by the service itself (BuildKit's keepStorage): Silo only measures it,
// so its free space is nothing apply can act on. A mount with no items at all is not one.
func IsServiceOnlyMount(snap *scan.Snapshot, mount string) bool {
	found := false
	for _, it := range snap.Items {
		if it.Mount != mount {
			continue
		}
		if it.Service == "" {
			return false
		}
		found = true
	}
	return found
}

// ServiceOnlyMounts lists the disks of the snapshot that IsServiceOnlyMount holds for.
func ServiceOnlyMounts(snap *scan.Snapshot) []string {
	var out []string
	for _, d := range snap.Disks {
		if IsServiceOnlyMount(snap, d.Mount) {
			out = append(out, d.Mount)
		}
	}
	return out
}

func planBudgets(snap *scan.Snapshot, disks []DiskPlan, o Options) []BudgetPlan {
	taken := map[string]bool{}
	totals := budget.Totals(snap)
	for _, d := range disks {
		for _, c := range d.Picked {
			taken[c.Item.ID] = true
			totals[c.Item.Owner] -= c.Reclaim
		}
	}
	var out []BudgetPlan
	over := overBudgetOwners(snap, rankBudgets(o))
	for _, st := range budget.OverBudget(budget.Check(totals, o.Budgets)) {
		bp := BudgetPlan{Owner: st.Owner, Total: st.Total, Max: st.Max, Need: st.Over, Reachable: true}
		var cands []Candidate
		for _, it := range snap.Items {
			if it.Owner != st.Owner || it.Size <= 0 || taken[it.ID] || ProtectReason(it, o) != "" {
				continue
			}
			if it.Kind == scan.KindBuildCache && it.Shared {
				continue
			}
			cands = append(cands, expandCosted(it, o)...)
		}
		Rank(cands, over, o.Now, o.Weight)
		bp.Picked, bp.Reclaim = Pick(cands, bp.Need)
		if bp.Reclaim < bp.Need {
			bp.Reachable, bp.Gap = false, bp.Need-bp.Reclaim
		}
		bp.Commands = Commands(bp.Picked, o)
		out = append(out, bp)
	}
	return out
}

func planDisk(snap *scan.Snapshot, d scan.Disk, o Options) DiskPlan {
	dp := DiskPlan{Disk: d, TargetPct: o.TargetPct, ProjectedPct: d.UsedPct(), Reachable: true, ServiceOnly: IsServiceOnlyMount(snap, d.Mount)}
	total := d.Used + d.Free
	if total == 0 {
		return dp
	}
	if h, ok := o.Headrooms[d.Mount]; ok {
		dp.Headroom = &h
	}
	dp.Need = NeedBytes(d, dp.Headroom, o.TargetPct)
	dp.Over = dp.Need > 0

	var cands []Candidate
	for _, it := range snap.Items {
		if it.Mount != d.Mount || it.Size <= 0 {
			continue
		}
		if why := ProtectReason(it, o); why != "" {
			dp.Protected = append(dp.Protected, Excluded{it, why})
			continue
		}
		if it.Kind == scan.KindBuildCache && it.Shared {
			dp.Protected = append(dp.Protected, Excluded{it, "shared build cache: frees nothing until its children go"})
			continue
		}
		cands = append(cands, expandCosted(it, o)...)
	}
	Rank(cands, overBudgetOwners(snap, rankBudgets(o)), o.Now, o.Weight)
	sort.SliceStable(dp.Protected, func(i, j int) bool { return dp.Protected[i].Item.Size > dp.Protected[j].Item.Size })

	if !dp.Over {
		return dp
	}
	must := MustBytes(d, dp.Headroom, o.TargetPct)
	dp.Picked, dp.Reclaim = PickKeepingWarm(cands, dp.Need, must, o.Now)
	dp.ProjectedPct = 100 * float64(d.Used-dp.Reclaim) / float64(total)
	if dp.Reclaim < must {
		dp.Reachable = false
		dp.Gap = must - dp.Reclaim
	}
	dp.Commands = Commands(dp.Picked, o)
	return dp
}

func expandCosted(it scan.Item, o Options) []Candidate {
	cs := Expand(it, o.ProtectRecent)
	for i := range cs {
		cs[i].Cost, cs[i].CostBytes = costOf(it, cs[i].Reclaim)
	}
	return cs
}

func ProtectReason(it scan.Item, o Options) string {
	if it.Service != "" {
		return "shared service " + it.Service + ": measure only"
	}
	name := it.Name
	if it.Kind == scan.KindImage {
		name = it.Ref
	}
	kind := map[string]string{scan.KindImage: "image", scan.KindVolume: "volume", scan.KindDir: "path"}[it.Kind]
	if o.Keep != nil && kind != "" {
		if kind == "path" {
			name = it.Path
		}
		if o.Keep.Keeps(kind, name) {
			return "keep rule"
		}
		for _, tag := range it.Tags {
			if o.Keep.Keeps(kind, tag) {
				return "keep rule"
			}
		}
	}
	if it.Unmeasured {
		return "not measured yet: " + it.StaleReason
	}
	if strings.HasPrefix(it.StaleReason, "walk cut") {
		return "walk cut short (" + it.StaleReason + "): size is a lower bound"
	}
	if it.Partial {
		return "some entries unreadable: size is a lower bound (scan as a user that can read it)"
	}
	if it.InUse {
		if it.Stopped {
			return "used by a stopped container (flagged: remove the container first)"
		}
		return "in use by a running container"
	}
	if Evicting(it) {
		// A hot cache is always "written recently": the per-unit protect-recent rule
		// (no bucket younger than the window) stands in for the item-level one.
		if len(it.Idle) == 0 {
			return "idle ages not measured yet (the next walk records them)"
		}
	} else if it.LastUsed.IsZero() && !o.IncludeUnknown {
		return "last used unknown, no evidence yet (use --include-unknown)"
	}
	if !Evicting(it) && !it.LastUsed.IsZero() && o.Now.Sub(it.LastUsed) < o.ProtectRecent {
		what := "last used"
		if it.Kind == scan.KindDir {
			what = "written"
		}
		return fmt.Sprintf("%s %s ago, inside protect-recent", what, Age(o.Now.Sub(it.LastUsed)))
	}
	if it.Owner == scan.OwnerUnknown && !o.IncludeUnknown {
		return "owner unknown (use --include-unknown)"
	}
	if o.Veto != nil {
		return o.Veto(it)
	}
	return ""
}

// Cost says what the next build pays after the item is gone.
func Cost(it scan.Item) (string, int64) { return costOf(it, it.Size) }

func costOf(it scan.Item, size int64) (string, int64) {
	sz := units.Human(size)
	switch it.Kind {
	case scan.KindImage:
		if it.Dangling {
			return "none (untagged image)", 0
		}
		return fmt.Sprintf("next job using %s pulls %s again", it.Ref, sz), size
	case scan.KindVolume:
		if strings.Contains(it.Name, "-cache-") && strings.HasPrefix(it.Name, "runner-") {
			return fmt.Sprintf("next job of %s starts with a cold cache (%s rebuilt)", it.Owner, sz), size
		}
		if it.Dangling {
			return "none if nothing needs its data (no container references it)", 0
		}
		return fmt.Sprintf("data lost (%s)", sz), size
	case scan.KindBuildCache:
		if it.Dangling {
			return "none (never reused)", 0
		}
		return fmt.Sprintf("next build rebuilds these layers cold (%s)", sz), size
	case scan.KindDir:
		if it.Sub == "proxy" {
			return fmt.Sprintf("proxy refills from upstream: %s re-downloaded on demand", sz), size
		}
		return fmt.Sprintf("cold rebuild of %s cache (%s recompiled or re-downloaded)", it.Name, sz), size
	}
	return "unknown", size
}

func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Commands renders the copy-pasteable commands for the picked items.
func Commands(picked []Candidate, o Options) []string {
	var cmds []string
	type bc struct {
		newest time.Time
		n      int
	}
	builds := map[string]*bc{}
	var order []string
	youngest := EvictCutoffs(picked)
	emitted := map[string]bool{}
	for _, c := range picked {
		it := c.Item
		switch it.Kind {
		case scan.KindImage:
			refs := it.Tags
			if len(refs) == 0 {
				refs = []string{it.Ref}
			}
			q := make([]string, len(refs))
			for i, r := range refs {
				q[i] = Quote(r)
			}
			cmds = append(cmds, "docker rmi "+strings.Join(q, " "))
		case scan.KindVolume:
			cmds = append(cmds, "docker volume rm "+Quote(it.Ref))
		case scan.KindDir:
			if c.Cutoff > 0 {
				if emitted[it.ID] {
					continue
				}
				emitted[it.ID] = true
				cmds = append(cmds, EvictCommand(it, youngest[it.ID], o.Now))
				continue
			}
			cmds = append(cmds, "find "+Quote(it.Path)+" -mindepth 1 -delete")
		case scan.KindBuildCache:
			b := builds[it.Builder]
			if b == nil {
				b = &bc{}
				builds[it.Builder] = b
				order = append(order, it.Builder)
			}
			b.n++
			if it.LastUsed.After(b.newest) {
				b.newest = it.LastUsed
			}
		}
	}
	for _, name := range order {
		b := builds[name]
		hours := PruneHours(b.newest, o)
		cmd := fmt.Sprintf("docker builder prune --force --filter until=%dh", hours)
		if name != "" {
			cmd = fmt.Sprintf("docker buildx prune --builder %s --force --filter until=%dh", Quote(name), hours)
		}
		cmds = append(cmds, cmd+fmt.Sprintf("   # %d records picked; the filter is by age, so it may free more", b.n))
	}
	return cmds
}

// PruneHours is the `until` filter, in hours, that reaches the newest picked
// build-cache record: rounded down so that record is included, never below
// the protect-recent window.
func PruneHours(newest time.Time, o Options) int {
	hours := int(math.Floor(o.Now.Sub(newest).Hours()))
	if newest.IsZero() || hours < 1 {
		hours = int(math.Max(1, math.Ceil(o.ProtectRecent.Hours())))
	}
	return hours
}

func Age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func rankBudgets(o Options) []config.Budget {
	return append(append([]config.Budget(nil), o.RankBudgets...), o.Budgets...)
}

// EvictCutoffs gives, per item, the smallest cutoff among its picked buckets:
// the single cutoff the executor deletes by (older buckets are included in it).
func EvictCutoffs(picked []Candidate) map[string]time.Duration {
	m := map[string]time.Duration{}
	for _, c := range picked {
		if c.Cutoff == 0 {
			continue
		}
		if cur, ok := m[c.Item.ID]; !ok || c.Cutoff < cur {
			m[c.Item.ID] = c.Cutoff
		}
	}
	return m
}

// EvictCommand is the copy-pasteable form of one evict action.
func EvictCommand(it scan.Item, cutoff time.Duration, now time.Time) string {
	at := now.Add(-cutoff).Local().Format("2006-01-02 15:04:05")
	if it.Evict == config.EvictFiles {
		return fmt.Sprintf("find %s -type f ! -newermt %s -delete   # files idle >= %s; silo also removes the directories this empties", Quote(it.Path), Quote(at), Age(cutoff))
	}
	if it.Evict == config.EvictGradle {
		return fmt.Sprintf("silo apply: removes the units of the Gradle home %s idle >= %s (build cache entries, wrapper dists and version caches but the newest, daemon logs, transforms, then the dependency downloads; each class counts its idle time against its refill cost)", Quote(it.Path), Age(cutoff))
	}
	if it.Evict == config.EvictCheckouts {
		return fmt.Sprintf("silo apply: removes each git checkout under %s idle >= %s (a directory holding .git; silo goes by the newest file inside) and the empty directories left behind", Quote(it.Path), Age(cutoff))
	}
	return fmt.Sprintf("find %s -mindepth 1 -maxdepth 1 ! -newermt %s -exec rm -rf {} +   # children idle >= %s; silo goes by the newest file inside each child", Quote(it.Path), Quote(at), Age(cutoff))
}
