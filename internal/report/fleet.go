package report

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
	"github.com/your-moon/silo/internal/units"
)

// MaxClockSkew is how far a host's clock may differ from the server's before the page says so.
const MaxClockSkew = 5 * time.Minute

// FleetRow is one line of the fleet page: what an operator needs to decide
// which host to look at first. Details stay on /hosts/<host>.
type FleetRow struct {
	Host string

	Crit, Warn int

	// The worst disk: soonest to fill, else the least free space against what it must keep.
	Mount    string
	UsedPct  float64
	Free     int64
	Keep     int64
	HasKeep  bool
	DaysFull float64
	HasDays  bool

	ScanAge       time.Duration
	Stale         bool
	Skew          time.Duration
	SkewBad       bool
	Cleanup       string
	CleanupFailed bool
	Version       string
	Drift         bool
	Flags         []string // legacy token, revoked, new host, config not from the server, mode, clock
}

// ratio is free space against what the disk must keep; no rule for it sorts last.
func (r FleetRow) ratio() float64 {
	if !r.HasKeep || r.Keep <= 0 {
		return math.Inf(1)
	}
	return float64(r.Free) / float64(r.Keep)
}

func (r FleetRow) days() float64 {
	if !r.HasDays {
		return math.Inf(1)
	}
	return r.DaysFull
}

// diskBefore orders two disks of one host (or two rows' worst disks): soonest
// to fill first, then least free against its keep.
func diskBefore(aDays, aRatio, bDays, bRatio float64) bool {
	if aDays != bDays {
		return aDays < bDays
	}
	return aRatio < bRatio
}

// Before is the fleet order, riskiest first: hosts with a crit alert, then
// the lowest days until full, then the lowest free/keep ratio, then the name.
func (r FleetRow) Before(o FleetRow) bool {
	if (r.Crit > 0) != (o.Crit > 0) {
		return r.Crit > 0
	}
	if r.days() != o.days() {
		return r.days() < o.days()
	}
	if r.ratio() != o.ratio() {
		return r.ratio() < o.ratio()
	}
	return r.Host < o.Host
}

// SortRows puts the riskiest host first.
func SortRows(rows []FleetRow) {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Before(rows[j]) })
}

// RelevantMounts are the mounts worth ranking as a host's worst disk: those that hold a configured cache, a
// clean root or the Docker data root (every scanned item sits on one of them). /boot is full on every host
// and says nothing about CI. With no such mount (nothing scanned yet) the set is empty and every disk counts.
func RelevantMounts(s *scan.Snapshot) map[string]bool {
	m := map[string]bool{}
	for _, it := range s.Items {
		if it.Mount != "" {
			m[it.Mount] = true
		}
	}
	return m
}

// Row condenses one host's insight to a fleet row.
func Row(h *insight.Host, o FleetOpts) FleetRow {
	r := FleetRow{Host: h.Name, ScanAge: h.Age, Skew: h.Skew, SkewBad: h.Skew > MaxClockSkew || h.Skew < -MaxClockSkew}
	for _, a := range h.Alerts {
		if a.Level == alerts.Crit {
			r.Crit++
		} else {
			r.Warn++
		}
		if a.Key == h.Name+"/stale" {
			r.Stale = true
		}
	}
	keep := map[string]int64{}
	for _, dp := range h.Plan.Disks {
		if dp.Headroom != nil {
			keep[dp.Disk.Mount] = dp.Headroom.Keep
		}
	}
	first := true
	var bestDays, bestRatio float64
	rel := RelevantMounts(h.Snap)
	for _, d := range h.Disks {
		if len(rel) > 0 && !rel[d.Disk.Mount] {
			continue // /boot and the like: not where the CI caches or Docker live
		}
		cand := FleetRow{Free: d.Disk.Free, DaysFull: d.F.DaysFull, HasDays: d.F.HasDaysFull}
		cand.Keep, cand.HasKeep = keep[d.Disk.Mount]
		if first || diskBefore(cand.days(), cand.ratio(), bestDays, bestRatio) {
			first, bestDays, bestRatio = false, cand.days(), cand.ratio()
			r.Mount, r.UsedPct, r.Free, r.Keep, r.HasKeep, r.DaysFull, r.HasDays = d.Disk.Mount, d.Disk.UsedPct(), d.Disk.Free, cand.Keep, cand.HasKeep, cand.DaysFull, cand.HasDays
		}
	}
	r.Cleanup = "no eviction yet"
	if lc := h.Snap.LastCheck; lc != nil {
		r.Cleanup += ", " + lastCheckShort(lc)
	}
	if la := h.Snap.LastApply; la != nil {
		r.Cleanup = fmt.Sprintf("%s ago, %s freed", plan.Age(h.Age+h.Snap.Time.Sub(la.Time)), units.Human(la.FreedBytes))
		if r.CleanupFailed = la.Failed > 0; r.CleanupFailed {
			r.Cleanup += fmt.Sprintf(", %d failed", la.Failed)
		}
	}
	if a := h.Snap.Agent; a != nil {
		r.Version = a.Version
		r.Drift = o.ServerVersion != "" && a.Version != "" && a.Version != o.ServerVersion
		if a.ConfigError != "" || a.ConfigNote != "" {
			r.Flags = append(r.Flags, "config from "+a.ConfigSource)
		}
		if a.Mode != "" && a.Mode != "auto" {
			r.Flags = append(r.Flags, "mode "+a.Mode)
		}
	} else if o.ServerVersion != "" {
		r.Drift = true // an agent too old to report its version
	}
	if m, ok := o.Meta[h.Name]; ok {
		switch {
		case m.Revoked:
			r.Flags = append(r.Flags, "token revoked")
		case m.Legacy:
			r.Flags = append(r.Flags, "legacy token")
		}
		if m.NewHost {
			r.Flags = append(r.Flags, "new host")
		}
	}
	if r.SkewBad {
		r.Flags = append(r.Flags, "clock "+skewText(r.Skew)+" off the server's")
	}
	return r
}

func skewText(d time.Duration) string {
	sign := "+"
	if d < 0 {
		sign, d = "-", -d
	}
	return sign + d.Round(time.Second).String()
}

// FleetOpts is what the fleet page needs besides the hosts.
type FleetOpts struct {
	ServerVersion string
	Meta          map[string]HostMeta
	FleetNotice   string
	Topo          *topo.View
	Failures      []alerts.Failure // alert webhooks that did not take their last message

	Groups map[string][]string // the hosts of every group in fleet.yaml, for the filter

	GitLab string // gitlab_url: link GitLab project ids to its web UI; empty = no project links

	CI      []ci.HostData       // every host's newest snapshot and recorded jobs: the CI speed section
	Prewarm map[string][]string // each host's pre-warm images from its config
	Pools   map[string][]string // runner_pools from fleet.yaml: runner names that accept the same jobs
	Memo    []memo.Stats        // `silo memo` hits and misses per project: the "Skipped steps" section

	BuildCache []buildcache.ProtoStats // remote build cache, one row per protocol: the "Build cache" section

	BuildCacheProjects []buildcache.ProjectStats // the same per project; under ui_projects through Own.BuildCacheProjects

	AutoCancel gitlab.AutoCancelStats // redundant pipelines canceled since server start; filtered via Own.AutoCancel
}

type buildCacheView struct {
	Proto, Entries, Size, Hits, Misses, Rate, Puts, Rejected string
}

type skippedView struct {
	Project string
	Hits    int
	Misses  int
	Minutes string
	Last    string
}

// HostsPage is the fleet: what needs attention, then one row per host, riskiest first.
type HostsPage struct {
	Rows     []fleetRowView
	Alerts   []alertView
	Figures  []figure
	Missing  []string // hosts with no readable scan
	Notice   string   // fleet.yaml refused
	Services []serviceView
	Failures []failureView
	Groups   map[string][]string
}

type fleetRowView struct {
	FleetRow
	FreeKeep, Days, Age string
	Hot                 bool
	Meter               meter
	Spark               *chart
}

// figure is one number of the pool as a whole.
type figure struct{ Label, Value, Note string }

type failureView struct {
	Webhook, Event, Key, Error, When string
	Pending                          int
}

// Fleet builds the hosts page.
func Fleet(hosts []*insight.Host, missing []string, now time.Time, o FleetOpts) HostsPage {
	rows := make([]FleetRow, 0, len(hosts))
	byName := make(map[string]*insight.Host, len(hosts))
	for _, h := range hosts {
		rows = append(rows, Row(h, o))
		byName[h.Name] = h
	}
	SortRows(rows)
	pg := HostsPage{Missing: missing, Notice: o.FleetNotice, Groups: o.Groups, Figures: figures(rows, o, now)}
	var warns []alertView
	for _, r := range rows {
		v := fleetRowView{FleetRow: r, Age: plan.Age(r.ScanAge), FreeKeep: "-", Days: "-"}
		h := byName[r.Host]
		if r.Mount != "" {
			v.FreeKeep = units.Human(r.Free)
			if r.HasKeep {
				v.FreeKeep += " / " + units.Human(r.Keep)
				v.Hot = r.Free < r.Keep
			}
			for _, d := range h.Disks {
				if d.Disk.Mount == r.Mount {
					v.Meter = newMeter(d.Disk.Used, d.Disk.Free, r.Keep, r.HasKeep)
					v.Spark = newChart(h.DiskPts[r.Mount], d.Disk.Used, d.Disk.Free, r.Keep, r.HasKeep)
				}
			}
		}
		if r.HasDays {
			v.Days = fmt.Sprintf("%.1f d", r.DaysFull)
		}
		for _, a := range h.Alerts {
			if a.Level == alerts.Crit {
				pg.Alerts = append(pg.Alerts, newAlert(h.Name, a))
			} else {
				warns = append(warns, newAlert(h.Name, a))
			}
		}
		pg.Rows = append(pg.Rows, v)
	}
	pg.Alerts = append(pg.Alerts, warns...)
	for _, f := range o.Failures {
		pg.Failures = append(pg.Failures, failureView{f.Webhook, f.Event, f.Key, f.Error, plan.Age(now.Sub(f.Time)) + " ago", f.Pending})
	}
	if o.Topo != nil {
		for _, sv := range o.Topo.Services {
			x := serviceView{Name: sv.Name, Kind: sv.Kind, Host: sv.Host, Where: sv.Where, UsedBy: sv.UsedBy, Size: "not measured", Rate: "-"}
			if sv.HasSize {
				x.Size = units.Human(sv.Size)
			}
			if sv.HasRate {
				x.Rate = perDay(sv.PerDay, true)
			}
			pg.Services = append(pg.Services, x)
		}
	}
	return pg
}

// figures sums up the whole pool, whatever the filter shows. A figure with nothing behind it is left out.
func figures(rows []FleetRow, o FleetOpts, now time.Time) []figure {
	var out []figure
	var soonest *FleetRow
	for i := range rows {
		if rows[i].HasDays && (soonest == nil || rows[i].DaysFull < soonest.DaysFull) {
			soonest = &rows[i]
		}
	}
	if soonest != nil {
		out = append(out, figure{"Soonest to fill", fmt.Sprintf("%.1f days", soonest.DaysFull), soonest.Host + " " + soonest.Mount})
	}
	var cleared int64
	evictions, jobs := 0, 0
	for _, h := range o.CI {
		if h.Snap != nil {
			for _, e := range h.Snap.Evictions {
				if now.Sub(e.Time) <= ci.Window {
					evictions++
					cleared += e.Bytes
				}
			}
		}
		for _, j := range h.Jobs {
			if now.Sub(j.Time) <= ci.Window {
				jobs++
			}
		}
	}
	if evictions > 0 {
		out = append(out, figure{"Cleared, 7 days", units.Human(cleared), fmt.Sprintf("%d evictions", evictions)})
	}
	if jobs > 0 {
		out = append(out, figure{"CI jobs, 7 days", fmt.Sprint(jobs), onHosts(len(o.CI))})
	}
	hits, saved := 0, 0.0
	for _, m := range o.Memo {
		hits += m.Hits
		saved += m.SavedS
	}
	if hits > 0 {
		out = append(out, figure{"Saved by skipping", fmt.Sprintf("%.0f min", saved/60), fmt.Sprintf("%d steps skipped", hits)})
	}
	return out
}

// JobTimesPage is job times per project and runner pool, and the steps silo memo skipped.
type JobTimesPage struct {
	ciPage
	Skipped []skippedView
}

// JobTimes builds the job times page.
func JobTimes(now time.Time, o FleetOpts) JobTimesPage {
	pg := JobTimesPage{ciPage: buildCI(o.CI, o.Prewarm, o.Pools, o.GitLab, now)}
	for _, m := range o.Memo {
		v := skippedView{Project: m.Label, Hits: m.Hits, Misses: m.Misses, Minutes: fmt.Sprintf("%.1f", m.SavedS/60), Last: "-"}
		if !m.LastHit.IsZero() {
			v.Last = plan.Age(now.Sub(m.LastHit)) + " ago"
		}
		pg.Skipped = append(pg.Skipped, v)
	}
	return pg
}

// CachesPage is what the pool keeps warm: the build cache, where each project is warm, duplicate caches, warm
// databases and pre-warmed images.
type CachesPage struct {
	Hosts      []string // the columns of Warm
	Warm       []warmView
	WarmMore   string
	Dups       []dupView
	Prewarm    []prewarmView
	DBs        []dbHostView
	BuildCache []buildCacheView

	BuildCacheProjects []buildCacheProjRow // BuildCache per project, the largest first
}

// Caches builds the caches page.
func Caches(now time.Time, o FleetOpts) CachesPage {
	c := buildCI(o.CI, o.Prewarm, o.Pools, o.GitLab, now)
	pg := CachesPage{Hosts: c.Hosts, Warm: c.Warm, WarmMore: c.WarmMore, Dups: c.Dups, Prewarm: c.Prewarm, DBs: dbViews(o.CI, now)}
	for _, b := range o.BuildCache {
		pg.BuildCache = append(pg.BuildCache, buildCacheView{Proto: b.Proto, Entries: fmt.Sprint(b.Entries), Size: units.Human(b.Bytes),
			Hits: fmt.Sprint(b.Hits), Misses: fmt.Sprint(b.Misses), Rate: fmt.Sprintf("%.0f%%", 100*b.HitRate()), Puts: fmt.Sprint(b.Puts), Rejected: fmt.Sprint(b.Rejected)})
	}
	pg.BuildCacheProjects = buildCacheProjects(o.BuildCacheProjects, o.CI, o.GitLab)
	return pg
}

func onHosts(n int) string {
	if n == 1 {
		return "on 1 host"
	}
	return fmt.Sprintf("on %d hosts", n)
}
