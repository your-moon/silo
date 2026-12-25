// Package insight derives everything a host page or alert run needs from a
// store of snapshots: forecasts, owner totals against budgets, alerts, plan.
package insight

import (
	"fmt"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/apply"
	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/topo"
)

type DiskInfo struct {
	Disk scan.Disk
	F    forecast.Result
}

type OwnerInfo struct {
	budget.Status
	Rate7d, Rate24h float64 // bytes per day
	HasRate         bool
}

type Host struct {
	Name    string
	Snap    *scan.Snapshot
	Prev    *scan.Snapshot
	Week    *scan.Snapshot
	Disks   []DiskInfo
	Owners  []OwnerInfo
	Alerts  []alerts.Alert
	Plan    plan.Plan
	Target  float64
	Age     time.Duration               // since the server received the newest snapshot (its own scan time for a local store)
	Skew    time.Duration               // host clock minus server clock when it arrived; zero when unknown
	Skipped int                         // unreadable snapshot files
	DiskPts map[string][]forecast.Point // used bytes per mount over the history window, oldest first
}

// Loaded is what one pass over a store keeps: the newest snapshot, its two
// baselines and the reduced series. It can be cached and turned into a Host
// again whenever the clock moves.
type Loaded struct {
	Newest   time.Time // file time of the newest snapshot, the cache key
	Cur      *scan.Snapshot
	Prev     *scan.Snapshot
	Week     *scan.Snapshot
	DiskPts  map[string][]forecast.Point
	OwnerPts map[string][]forecast.Point
	Skipped  int
}

func (l *Loaded) Host(cfg *config.Config, now time.Time, target float64) *Host {
	return l.HostWith(cfg, now, target, nil)
}

// maxWeekDrift is how far past 7 days the cached week baseline may drift before Append asks for a full Read.
const maxWeekDrift = 6 * time.Hour

// Append returns a new immutable Loaded incorporating one live snapshot newer than l.Newest without re-reading
// the store from disk. It returns (nil, false) whenever a full Read is needed (out-of-order/replayed snapshot,
// or the 7-day baseline needs re-selecting).
func (l *Loaded) Append(snap *scan.Snapshot, newest time.Time) (*Loaded, bool) {
	if l == nil || l.Cur == nil || snap == nil || snap.Replayed || newest.IsZero() {
		return nil, false
	}
	if !newest.After(l.Newest) || !snap.Time.After(l.Cur.Time) {
		return nil, false
	}
	cutoff := newest.Add(-state.HistoryWindow)
	if l.Week == nil {
		// Once history crosses MinWeekBaseline, fall back to Read once so Week is picked accurately.
		for _, pts := range l.DiskPts {
			if len(pts) > 0 && newest.Sub(pts[0].T) >= state.MinWeekBaseline {
				return nil, false
			}
		}
	} else if newest.Sub(l.Week.Time) > 7*forecast.Day+maxWeekDrift {
		return nil, false
	}
	trim := func(pts []forecast.Point) []forecast.Point {
		i := 0
		for i < len(pts) && pts[i].T.Before(cutoff) {
			i++
		}
		out := make([]forecast.Point, len(pts)-i, len(pts)-i+1)
		copy(out, pts[i:])
		return out
	}
	diskPts := make(map[string][]forecast.Point, len(l.DiskPts)+len(snap.Disks))
	for m, pts := range l.DiskPts {
		if t := trim(pts); len(t) > 0 {
			diskPts[m] = t
		}
	}
	for _, d := range snap.Disks {
		diskPts[d.Mount] = append(diskPts[d.Mount], forecast.Point{T: snap.Time, V: d.Used})
	}
	ownerPts := make(map[string][]forecast.Point, len(l.OwnerPts))
	for o, pts := range l.OwnerPts {
		if t := trim(pts); len(t) > 0 {
			ownerPts[o] = t
		}
	}
	for o, n := range budget.FreshTotals(snap) {
		ownerPts[o] = append(ownerPts[o], forecast.Point{T: snap.Time, V: n})
	}
	return &Loaded{
		Newest:   newest,
		Cur:      snap,
		Prev:     l.Cur,
		Week:     l.Week,
		DiskPts:  diskPts,
		OwnerPts: ownerPts,
		Skipped:  l.Skipped,
	}, true
}

// HostWith is Host for a host whose disks back guest disk files: growth (by mount) is what the guests may still take.
func (l *Loaded) HostWith(cfg *config.Config, now time.Time, target float64, growth map[string]topo.GrowthInfo) *Host {
	h := ComputeWith(l.Cur, l.Prev, l.Week, l.DiskPts, l.OwnerPts, cfg, now, target, growth)
	h.Skipped = l.Skipped
	return h
}

func Load(store state.Store, cfg *config.Config, now time.Time, target float64) (*Host, error) {
	l, err := Read(store)
	if err != nil {
		return nil, err
	}
	return l.Host(cfg, now, target), nil
}

// Read streams the store once (one snapshot in memory at a time, plus the
// two baselines).
func Read(store state.Store) (*Loaded, error) {
	newest := store.Newest()
	if newest.IsZero() {
		return nil, fmt.Errorf("no snapshot in %s", store.Dir)
	}
	diskPts := map[string][]forecast.Point{}
	ownerPts := map[string][]forecast.Point{}
	var last, prev, weekCand *scan.Snapshot
	weekTarget := newest.Add(-7 * forecast.Day)
	skipped := store.Each(newest.Add(-state.HistoryWindow), func(s *scan.Snapshot) {
		for _, d := range s.Disks {
			diskPts[d.Mount] = append(diskPts[d.Mount], forecast.Point{T: s.Time, V: d.Used})
		}
		for o, n := range budget.FreshTotals(s) {
			ownerPts[o] = append(ownerPts[o], forecast.Point{T: s.Time, V: n})
		}
		if last != nil {
			prev = last
		}
		last = s
		if newest.Sub(s.Time) >= state.MinWeekBaseline && !s.Time.Equal(newest) {
			if weekCand == nil || abs(s.Time.Sub(weekTarget)) < abs(weekCand.Time.Sub(weekTarget)) {
				weekCand = s
			}
		}
	})
	cur := last
	if cur == nil {
		return nil, fmt.Errorf("no readable snapshot in %s", store.Dir)
	}
	var hist []*scan.Snapshot
	if weekCand != nil {
		hist = append(hist, weekCand)
	}
	if prev != nil && prev != weekCand {
		hist = append(hist, prev)
	}
	sort.Slice(hist, func(i, j int) bool { return hist[i].Time.Before(hist[j].Time) })
	p, w := state.Baselines(cur, hist)
	return &Loaded{Newest: newest, Cur: cur, Prev: p, Week: w, DiskPts: diskPts, OwnerPts: ownerPts, Skipped: len(skipped)}, nil
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Compute is the pure part of Load.
func Compute(cur, prev, week *scan.Snapshot, diskPts, ownerPts map[string][]forecast.Point, cfg *config.Config, now time.Time, target float64) *Host {
	return ComputeWith(cur, prev, week, diskPts, ownerPts, cfg, now, target, nil)
}

// ComputeWith is Compute with the growth of the guests each disk backs.
func ComputeWith(cur, prev, week *scan.Snapshot, diskPts, ownerPts map[string][]forecast.Point, cfg *config.Config, now time.Time, target float64, growth map[string]topo.GrowthInfo) *Host {
	h := &Host{Name: cur.Host, Snap: cur, Prev: prev, Week: week, Target: target, Age: now.Sub(cur.SeenAt()), Skew: cur.ClockSkew(), DiskPts: diskPts}
	fc := map[string]forecast.Result{}
	for _, d := range cur.Disks {
		f := forecast.Forecast(diskPts[d.Mount], d.Free, cur.Time)
		fc[d.Mount] = f
		h.Disks = append(h.Disks, DiskInfo{d, f})
	}
	for _, st := range budget.Check(budget.Totals(cur), cfg.Budgets) {
		oi := OwnerInfo{Status: st}
		r7, n, ok := forecast.Rate(ownerPts[st.Owner], cur.Time, 7*forecast.Day)
		oi.Rate7d, oi.HasRate = r7, ok && n >= 2
		oi.Rate24h, _, _ = forecast.Rate(ownerPts[st.Owner], cur.Time, forecast.Day)
		h.Owners = append(h.Owners, oi)
	}
	var owners []budget.Status
	for _, o := range h.Owners {
		owners = append(owners, o.Status)
	}
	headrooms := plan.HeadroomsWith(cfg, cur.Disks, growth)
	keep := make(map[string]int64, len(headrooms))
	for m, hr := range headrooms {
		keep[m] = hr.Keep
	}
	h.Alerts = alerts.Compute(alerts.Input{Host: cur.Host, Snap: cur, Forecasts: fc, Owners: owners, Now: now,
		Interval: cfg.Interval(), Limits: cfg.Thresholds(), Headrooms: keep})
	// Always on, whatever guest_headroom says: free space that could not take the guests filling up on top of
	// this disk's own reserve.
	for _, d := range cur.Disks {
		if g, ok := growth[d.Mount]; ok && g.Bytes > 0 {
			if need := plan.HeadroomFor(cfg, d).Keep + g.Bytes; d.Free < need {
				h.Alerts = append(h.Alerts, alerts.Overcommitted(cur.Host, d.Mount, d.Free, need, g.Note+" on top of its own reserve"))
			}
		}
	}
	// The page plans through the same policy apply uses (apply.Policy): nothing apply would refuse is shown as
	// something the cleanup will do.
	var sandbox []string
	if cur.Agent != nil {
		sandbox = apply.SandboxRoots(cur.Agent.SandboxProblems)
	}
	pol := apply.NewPolicy(cfg, sandbox)
	h.Plan = plan.Build(cur, pol.Options(plan.Options{Headrooms: headrooms, TargetPct: target, ProtectRecent: 2 * time.Hour, Now: cur.Time, Budgets: cfg.Budgets}))
	return h
}
