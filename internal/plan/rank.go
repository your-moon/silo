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
	"github.com/your-moon/silo/internal/topo"
	"github.com/your-moon/silo/internal/units"
)

// Headroom is the free space one disk keeps. The cleanup acts only when free
// drops below Keep, and then frees until free >= Keep+Hysteresis.
type Headroom struct {
	MinFree    int64 // from config or the default
	Burst      int64 // largest rise between two scans <= 30 min apart in the last 7 days
	Keep       int64 // max(MinFree, 1.5 x Burst) + what guests may still grow, never more than half the disk
	Hysteresis int64 // max(5GiB, Keep/4)
	Own        int64 // Keep without the guests' share
	Guest      int64 // what the guest disk files backed by this disk may still grow (counted in Keep)
	GuestNote  string
}

const minHysteresis = 5 << 30

// NewHeadroom is the pure rule behind a disk's headroom.
func NewHeadroom(minFree, burst, diskSize int64) Headroom {
	return NewHeadroomWithGuests(minFree, burst, diskSize, topo.GrowthInfo{})
}

// NewHeadroomWithGuests is NewHeadroom for a disk that holds guest disk files: it keeps its own
// max(minFree, 1.5 x burst) plus what its guests may still grow (topo.GuestGrowth), because a guest can fill its
// free space at any time and the file then takes that space from this disk. Still never more than half the disk.
func NewHeadroomWithGuests(minFree, burst, diskSize int64, g topo.GrowthInfo) Headroom {
	own := minFree
	if b := burst * 3 / 2; b > own {
		own = b
	}
	if g.Bytes < 0 {
		g.Bytes = 0
	}
	keep := own + g.Bytes
	if diskSize > 0 && keep > diskSize/2 { // a bad config must not make a small disk evict forever
		keep = diskSize / 2
	}
	if own > keep {
		own = keep
	}
	hyst := keep / 4
	if hyst < minHysteresis {
		hyst = minHysteresis
	}
	return Headroom{MinFree: minFree, Burst: burst, Keep: keep, Hysteresis: hyst, Own: own, Guest: keep - own, GuestNote: g.Note}
}

// HeadroomFor is NewHeadroom with the config's min_free and the burst the
// scan recorded on the disk.
func HeadroomFor(cfg *config.Config, d scan.Disk) Headroom {
	return NewHeadroom(cfg.MinFree(d.Mount, d.Size), d.Burst, d.Size)
}

// Headrooms maps every disk of the snapshot to its headroom.
func Headrooms(cfg *config.Config, disks []scan.Disk) map[string]Headroom {
	return HeadroomsWith(cfg, disks, nil)
}

// HeadroomsWith is Headrooms with the growth of the guests each disk backs (by mount, from the pool server).
// The config can switch the guest term off (guest_headroom: false).
func HeadroomsWith(cfg *config.Config, disks []scan.Disk, guests map[string]topo.GrowthInfo) map[string]Headroom {
	m := map[string]Headroom{}
	for _, d := range disks {
		var g topo.GrowthInfo
		if cfg.GuestHeadroomOn() {
			g = guests[d.Mount]
		}
		m[d.Mount] = NewHeadroomWithGuests(cfg.MinFree(d.Mount, d.Size), d.Burst, d.Size, g)
	}
	return m
}

// NeedFree is how many bytes to free now: 0 while free >= Keep, otherwise
// enough to reach Keep+Hysteresis.
func (h Headroom) NeedFree(free int64) int64 {
	if h.Keep <= 0 || free >= h.Keep {
		return 0
	}
	return h.Keep + h.Hysteresis - free
}

// NeedBytes combines the headroom rule with the optional hard cap on used%
// (capPct <= 0 is off). Either trigger acts; the larger need wins.
func NeedBytes(d scan.Disk, h *Headroom, capPct float64) int64 {
	var need int64
	if h != nil {
		need = h.NeedFree(d.Free)
	}
	if capPct > 0 {
		total := d.Used + d.Free
		if over := d.Used - int64(math.Floor(capPct/100*float64(total))); over > need {
			need = over
		}
	}
	return need
}

// WarmWithin is how recently a cache was used to count as warm: the next build most likely reads it again.
const WarmWithin = 24 * time.Hour

// warmMargin is the most warm bytes may give on top of the reserve, so that the next job's first files do not put
// the disk below it again at once.
const warmMargin = 1 << 30

// MustBytes is the part of NeedBytes that may cost warm bytes: what brings the disk back to its reserve (or under
// the hard cap). The rest of the need is hysteresis, a margin that is worth idle bytes only.
func MustBytes(d scan.Disk, h *Headroom, capPct float64) int64 {
	if h != nil && h.Hysteresis > warmMargin {
		c := *h
		c.Hysteresis = warmMargin
		h = &c
	}
	return NeedBytes(d, h, capPct)
}

// Warm reports whether a candidate was used within WarmWithin, or may have been (its last use is unknown).
// An orphan is never warm: nothing will read it again.
func Warm(c Candidate, now time.Time) bool {
	if c.Orphan {
		return false
	}
	return UnknownUse(c) || idleHours(c, now) < WarmWithin.Hours()
}

// Class is what the item costs to refill: checkout, image, proxy, cache or buildkit.
func Class(it scan.Item) string {
	switch it.Kind {
	case scan.KindImage:
		return "image"
	case scan.KindDBTemplate:
		return "db-template"
	case scan.KindBuildCache:
		return "buildkit"
	case scan.KindDir:
		if it.Sub == "proxy" {
			return "proxy"
		}
		if strings.Contains(it.Path, "/builds/") {
			return "checkout"
		}
	}
	return "cache"
}

func weightOf(it scan.Item, w func(string) float64) float64 {
	if w == nil {
		w = func(c string) float64 { return config.DefaultWeights[c] }
	}
	v := w(Class(it))
	if v <= 0 {
		v = 4
	}
	if it.Kind == scan.KindBuildCache {
		v *= math.Log2(2 + float64(it.UsageCount))
	}
	return v
}

func idleHours(c Candidate, now time.Time) float64 {
	if c.Cutoff > 0 {
		return c.Cutoff.Hours()
	}
	if c.Item.LastUsed.IsZero() {
		return 0
	}
	return math.Max(0, now.Sub(c.Item.LastUsed).Hours())
}

// Score is idle_hours / weight: staleness per unit of refill cost. Higher goes first. Size is not in it: a
// big cache is not a better victim for being big (it is the costliest to refill and often the hottest); size
// only decides how many candidates are taken until the need is met (Pick).
func Score(c Candidate, now time.Time, w func(string) float64) float64 {
	return idleHours(c, now) / weightOf(c.Item, w)
}

const (
	tierOrphan     = iota
	tierOverBudget // an owner above an enforced budget
	tierRest
	tierUnknownUse // emptied whole on a noatime mount: its last use is unknown, so it goes after everything with a known one
)

// UnknownUse is true for a whole-mode directory whose last use cannot be read (noatime mount).
func UnknownUse(c Candidate) bool { return c.Cutoff == 0 && c.Item.NoAtime && !Evicting(c.Item) }

// Evicting reports whether the item is freed in parts, oldest first.
func Evicting(it scan.Item) bool {
	return it.Kind == scan.KindDir && (it.Evict == config.EvictChildren || it.Evict == config.EvictFiles || it.Evict == config.EvictCheckouts || it.Evict == config.EvictGradle)
}

// Expand turns an item into its candidates: itself, or one candidate per idle
// bucket for evict items. Bucket Reclaim is the increment over the next older
// bucket, so picking the 7d bucket after the 30d one counts each byte once.
// Buckets younger than protect-recent are never offered.
func Expand(it scan.Item, protect time.Duration) []Candidate {
	if !Evicting(it) {
		return []Candidate{{Item: it, Reclaim: it.Size, Orphan: it.Dangling}}
	}
	b := append([]scan.IdleBucket(nil), it.Idle...)
	sort.Slice(b, func(i, j int) bool { return b[i].Hours < b[j].Hours })
	var out []Candidate
	for i, x := range b {
		cut := time.Duration(x.Hours) * time.Hour
		if cut < protect {
			continue
		}
		incr := x.Bytes
		if i+1 < len(b) {
			incr -= b[i+1].Bytes
		}
		if incr <= 0 {
			continue
		}
		out = append(out, Candidate{Item: it, Cutoff: cut, Reclaim: incr, Orphan: it.Dangling})
	}
	return out
}

// Title is the row label of a candidate.
func (c Candidate) Title() string {
	if c.Cutoff > 0 {
		return fmt.Sprintf("%s (units idle >= %s)", c.Item.Name, Age(c.Cutoff))
	}
	return c.Item.Name
}

func refillWord(w float64) string {
	switch {
	case w <= 1:
		return "cheap to refill"
	case w <= 2:
		return "moderate to refill"
	}
	return "costly to refill"
}

func overBudgetOwners(snap *scan.Snapshot, budgets []config.Budget) map[string]bool {
	out := map[string]bool{}
	if len(budgets) == 0 {
		return out
	}
	for _, st := range budget.OverBudget(budget.Check(budget.Totals(snap), budgets)) {
		out[st.Owner] = true
	}
	return out
}

// Rank orders candidates: orphans, then items of owners over an enforced budget, then the rest by highest
// score, then the items whose last use is unknown (noatime). It sets Why on each.
func Rank(cands []Candidate, over map[string]bool, now time.Time, w func(string) float64) {
	for i := range cands {
		c := &cands[i]
		switch {
		case c.Orphan:
			c.Tier = tierOrphan
		case UnknownUse(*c):
			c.Tier = tierUnknownUse
		case over[c.Item.Owner]:
			c.Tier = tierOverBudget
		default:
			c.Tier = tierRest
		}
		c.Score = Score(*c, now, w)
		idle := "idle unknown"
		if h := idleHours(*c, now); h > 0 || c.Cutoff > 0 {
			if c.Cutoff > 0 {
				idle = "units idle >= " + Age(c.Cutoff)
			} else if c.Item.NoAtime {
				idle = "last use unknown (noatime), written " + Age(time.Duration(h*float64(time.Hour))) + " ago"
			} else {
				idle = "idle " + Age(time.Duration(h*float64(time.Hour)))
			}
		}
		parts := []string{idle, units.Human(c.Reclaim)}
		switch c.Tier {
		case tierOrphan:
			parts = append(parts, "orphan")
		case tierOverBudget:
			parts = append(parts, "owner over its enforced budget")
		}
		parts = append(parts, refillWord(weightOf(c.Item, w)))
		c.Why = strings.Join(parts, ", ")
	}
	capBucketScores(cands)
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Item.ID != b.Item.ID {
			return a.Item.ID < b.Item.ID
		}
		return a.Cutoff > b.Cutoff // one item's buckets: oldest first
	})
}

// capBucketScores makes an evict item's scores never rise toward its younger
// buckets (each is capped at the score of every older bucket), so the rank
// takes its buckets oldest first and a pick never reaches past what it needs.
func capBucketScores(cands []Candidate) {
	byItem := map[string][]int{}
	for i, c := range cands {
		if c.Cutoff > 0 {
			byItem[c.Item.ID] = append(byItem[c.Item.ID], i)
		}
	}
	for _, idx := range byItem {
		sort.Slice(idx, func(a, b int) bool { return cands[idx[a]].Cutoff > cands[idx[b]].Cutoff })
		cap := math.Inf(1)
		for _, i := range idx {
			if cands[i].Score > cap {
				cands[i].Score = cap
			}
			cap = cands[i].Score
		}
	}
}

// Pick takes candidates in rank order until need bytes are reached.
func Pick(cands []Candidate, need int64) (picked []Candidate, got int64) {
	return PickKeepingWarm(cands, need, need, time.Time{})
}

// PickKeepingWarm takes candidates in rank order until need bytes are reached,
// but takes a warm one only while must bytes are not. Taking a bucket of an
// evict item first takes that item's older buckets, so the executor's single
// cutoff never frees bytes the plan did not count.
func PickKeepingWarm(cands []Candidate, need, must int64, now time.Time) (picked []Candidate, got int64) {
	siblings := map[string][]Candidate{} // evict buckets by item, oldest first
	for _, c := range cands {
		if c.Cutoff > 0 {
			siblings[c.Item.ID] = append(siblings[c.Item.ID], c)
		}
	}
	for _, s := range siblings {
		sort.Slice(s, func(i, j int) bool { return s[i].Cutoff > s[j].Cutoff })
	}
	youngest := map[string]time.Duration{} // smallest cutoff taken so far, per item
	take := func(c Candidate) {
		picked = append(picked, c)
		got += c.Reclaim
	}
	for _, c := range cands {
		if got >= need {
			break
		}
		if got >= must && Warm(c, now) {
			continue
		}
		if c.Cutoff == 0 {
			take(c)
			continue
		}
		cur, has := youngest[c.Item.ID]
		if has && cur <= c.Cutoff {
			continue // an older-or-equal pick already covers it
		}
		for _, s := range siblings[c.Item.ID] {
			if s.Cutoff < c.Cutoff || (has && s.Cutoff >= cur) {
				continue
			}
			take(s)
		}
		youngest[c.Item.ID] = c.Cutoff
	}
	return picked, got
}
