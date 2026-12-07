package report

import (
	"fmt"
	"html/template"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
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

// FilterRows keeps the rows whose host is in members (nil: no group filter)
// and whose name contains q (case-insensitive; empty: all).
func FilterRows(rows []FleetRow, members map[string]bool, q string) []FleetRow {
	q = strings.ToLower(strings.TrimSpace(q))
	var out []FleetRow
	for _, r := range rows {
		if members != nil && !members[r.Host] {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(r.Host), q) {
			continue
		}
		out = append(out, r)
	}
	return out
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
		r.Cleanup = fmt.Sprintf("%s ago, %s freed, %d done, %d failed", plan.Age(h.Age+h.Snap.Time.Sub(la.Time)), units.Human(la.FreedBytes), la.Done, la.Failed)
		r.CleanupFailed = la.Failed > 0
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
	Refresh       bool
	ServerVersion string
	Meta          map[string]HostMeta
	FleetNotice   string
	Topo          *topo.View
	Failures      []alerts.Failure // alert webhooks that did not take their last message

	Groups  []string        // every group name in fleet.yaml, for the filter
	Group   string          // the group asked for ("" = all)
	Members map[string]bool // that group's hosts; nil with a non-empty Group = no such group
	Query   string          // host name search

	GitLab string // gitlab_url: link GitLab project ids to its web UI; empty = no project links

	CI      []ci.HostData       // every host's newest snapshot and recorded jobs: the CI speed section
	Prewarm map[string][]string // each host's pre-warm images from its config
	Pools   map[string][]string // runner_pools from fleet.yaml: runner names that accept the same jobs
	Memo    []memo.Stats        // `silo memo` hits and misses per project: the "Skipped steps" section

	BuildCache []buildcache.ProtoStats // remote build cache, one row per protocol: the "Build cache" section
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

type fleetPage struct {
	Refresh      bool
	Rows         []fleetRowView
	Total, Shown int
	CritHosts    int
	Missing      []string
	Notice       string
	Services     []serviceView
	Failures     []failureView
	Groups       []string
	Group, Query string
	NoSuchGroup  bool
	CI           ciPage
	DBs          []dbHostView
	Skipped      []skippedView
	BuildCache   []buildCacheView
}

type fleetRowView struct {
	FleetRow
	Disk, FreeKeep, Days, Age, SkewNote string
	Hot                                 bool
}

type failureView struct {
	Webhook, Event, Key, Error, When string
	Pending                          int
}

// Fleet writes the fleet page: one line per host, riskiest first. The table
// is the only per-host content; hosts link to their own page.
func Fleet(w io.Writer, hosts []*insight.Host, missing []string, now time.Time, o FleetOpts) error {
	rows := make([]FleetRow, 0, len(hosts))
	for _, h := range hosts {
		rows = append(rows, Row(h, o))
	}
	SortRows(rows)
	pg := fleetPage{Refresh: o.Refresh, Total: len(rows), Missing: missing, Notice: o.FleetNotice, Groups: o.Groups, Group: o.Group, Query: o.Query}
	var members map[string]bool
	if o.Group != "" {
		members = o.Members
		if members == nil {
			members = map[string]bool{}
			pg.NoSuchGroup = true
		}
	}
	rows = FilterRows(rows, members, o.Query)
	pg.Shown = len(rows)
	for _, r := range rows {
		v := fleetRowView{FleetRow: r, Age: plan.Age(r.ScanAge), Disk: "-", FreeKeep: "-", Days: "-"}
		if r.Mount != "" {
			v.Disk = fmt.Sprintf("%s %.0f%% used", r.Mount, r.UsedPct)
			v.FreeKeep = units.Human(r.Free)
			if r.HasKeep {
				v.FreeKeep += " / " + units.Human(r.Keep)
				v.Hot = r.Free < r.Keep
			}
		}
		if r.HasDays {
			v.Days = fmt.Sprintf("%.1f d", r.DaysFull)
		}
		if r.Crit > 0 {
			pg.CritHosts++
		}
		pg.Rows = append(pg.Rows, v)
	}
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
	pg.CI = buildCI(o.CI, o.Prewarm, o.Pools, o.GitLab, now)
	pg.DBs = dbViews(o.CI, now)
	for _, b := range o.BuildCache {
		pg.BuildCache = append(pg.BuildCache, buildCacheView{Proto: b.Proto, Entries: fmt.Sprint(b.Entries), Size: units.Human(b.Bytes),
			Hits: fmt.Sprint(b.Hits), Misses: fmt.Sprint(b.Misses), Rate: fmt.Sprintf("%.0f%%", 100*b.HitRate()), Puts: fmt.Sprint(b.Puts), Rejected: fmt.Sprint(b.Rejected)})
	}
	for _, m := range o.Memo {
		v := skippedView{Project: m.Label, Hits: m.Hits, Misses: m.Misses, Minutes: fmt.Sprintf("%.1f", m.SavedS/60), Last: "-"}
		if !m.LastHit.IsZero() {
			v.Last = plan.Age(now.Sub(m.LastHit)) + " ago"
		}
		pg.Skipped = append(pg.Skipped, v)
	}
	return fleetTpl.Execute(w, pg)
}

var fleetTpl = template.Must(template.New("fleet").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="60">{{end}}
<title>Silo pool</title>
<style>
:root{--bg:#fff;--fg:#1b1b1b;--mut:#666;--line:#ddd;--warn:#b00020;--lnk:#1a55c8}
@media (prefers-color-scheme:dark){:root{--bg:#161616;--fg:#e6e6e6;--mut:#9a9a9a;--line:#333;--warn:#ff6b6b;--lnk:#8ab4ff}}
body{background:var(--bg);color:var(--fg);font:15px/1.5 system-ui,sans-serif;max-width:1180px;margin:2rem auto;padding:0 1rem}
a{color:var(--lnk)}
h1{font-size:1.4rem}h3{font-size:1.05rem;margin-top:1.8rem;border-bottom:1px solid var(--line);padding-bottom:.2rem}
table{border-collapse:collapse;width:100%;font-size:.9rem}th,td{text-align:left;padding:.25rem .6rem .25rem 0;border-bottom:1px solid var(--line);vertical-align:top}
td.n,th.n{text-align:right;white-space:nowrap}.mut{color:var(--mut)}.warn{color:var(--warn)}
form{margin:.8rem 0}input,select,button{font:inherit;color:inherit;background:var(--bg);border:1px solid var(--line);padding:.15rem .4rem}
</style></head><body>
<h1>Silo pool</h1>
<p class="mut">{{.Total}} hosts{{if ne .Shown .Total}}, {{.Shown}} shown{{end}}{{if .CritHosts}}, <span class="warn">{{.CritHosts}} with a critical alert</span>{{end}}. Riskiest first. This page deletes nothing. {{if .Refresh}}Refreshes every 60 s.{{end}}</p>
<form method="get" action="/">{{if .Groups}}<label>Group <select name="group"><option value="">all</option>{{$g := .Group}}{{range .Groups}}<option value="{{.}}"{{if eq . $g}} selected{{end}}>{{.}}</option>{{end}}</select></label> {{end}}<label>Host <input type="search" name="q" value="{{.Query}}" placeholder="name contains"></label> <button type="submit">Filter</button>{{if or .Group .Query}} <a href="/">clear</a>{{end}}</form>
{{if .NoSuchGroup}}<p class="warn">No group {{.Group}} in fleet.yaml.</p>{{end}}
{{range .Missing}}<p class="warn">host {{.}}: no readable scan</p>{{end}}
{{if .Notice}}<p class="warn">{{.Notice}}</p>{{end}}
{{range .Failures}}<p class="warn">alert webhook {{.Webhook}} did not take its {{.Event}} message for {{.Key}} ({{.When}}): {{.Error}}. {{.Pending}} message(s) wait.</p>{{end}}
<table><tr><th>Host</th><th>Worst disk</th><th class="n">Free / keep</th><th class="n">Days to full</th><th>Alerts</th><th>Last cleanup</th><th>Version</th><th>Scan age</th><th>Flags</th></tr>
{{range .Rows}}<tr><td><a href="/hosts/{{.Host}}">{{.Host}}</a></td><td>{{.Disk}}</td><td class="n{{if .Hot}} warn{{end}}">{{.FreeKeep}}</td><td class="n">{{.Days}}</td><td>{{if .Crit}}<span class="warn">{{.Crit}} crit</span>{{end}}{{if and .Crit .Warn}}, {{end}}{{if .Warn}}{{.Warn}} warn{{end}}{{if not (or .Crit .Warn)}}none{{end}}</td><td{{if .CleanupFailed}} class="warn"{{end}}>{{.Cleanup}}</td><td{{if .Drift}} class="warn"{{end}}>{{if .Version}}{{.Version}}{{else}}-{{end}}{{if .Drift}} (drift){{end}}</td><td{{if .Stale}} class="warn"{{end}}>{{.Age}}</td><td class="warn">{{range $i, $f := .Flags}}{{if $i}}, {{end}}{{$f}}{{end}}</td></tr>{{else}}<tr><td colspan="9" class="mut">No host matches.</td></tr>{{end}}</table>
{{if .Services}}<h3>Shared services</h3>
<p class="mut">Used by several hosts. Measure only: cleanup never touches them and they count against no owner budget.</p>
<table><tr><th>Service</th><th>Kind</th><th>Host</th><th>Where</th><th class="n">Size</th><th class="n">Growth, 7 d</th><th>Used by</th></tr>
{{range .Services}}<tr><td>{{.Name}}</td><td>{{.Kind}}</td><td>{{.Host}}</td><td>{{.Where}}</td><td class="n">{{.Size}}</td><td class="n">{{.Rate}}</td><td>{{.UsedBy}}</td></tr>{{end}}</table>{{end}}
{{with .CI}}{{if .Any}}<h2 id="ci">CI speed</h2>
<p class="mut">Job times come from each runner's own journal (no GitLab token); p50 and p90 are of the jobs that passed, over 7 days. Runners are compared only inside a pool (runners that accept the same jobs, fleet.yaml runner_pools); a runner in no pool is listed and never compared.</p>
<table><tr><th>Host</th><th class="n">Jobs, 7 d</th><th class="n">Evictions, 7 d</th><th class="n">of which shared caches</th><th></th></tr>
{{range .HostLines}}<tr><td>{{.Host}}</td><td class="n">{{.Jobs}}</td><td class="n">{{.Evictions}}</td><td class="n">{{.Shared}}</td><td{{if .Bad}} class="warn"{{end}}>{{.Note}}</td></tr>{{end}}</table>
{{if .Projects}}<h3>Job times per project, by runner pool</h3>
<table><tr><th>Project</th><th class="n">Jobs</th><th class="n">Failed</th><th>Runners</th><th></th></tr>
{{range .Projects}}<tr><td>{{if .Link}}<a href="{{.Link}}">{{.Project}}</a>{{else}}{{.Project}}{{end}}</td><td class="n">{{.Jobs}}</td><td class="n">{{.Failed}}</td><td>{{range $i, $p := .Pools}}{{if $i}}<br>{{end}}<span class="mut">{{$p.Heading}}</span>{{range $p.Lines}}<br>{{.}}{{end}}{{end}}{{range .Evicted}}<br><span class="mut">{{.}}</span>{{end}}</td><td class="warn">{{.Note}}</td></tr>{{end}}</table>
{{if $.CI.ProjMore}}<p class="mut">{{$.CI.ProjMore}} not shown.</p>{{end}}{{end}}
{{if .Warm}}<h3>Warmth: where each project's caches are kept</h3>
<p class="mut">Checkouts are the runner's git working copies, caches its per-project cache volumes. A project is flagged cold on a host only when a runner there would keep that kind of cache (shell runner: checkout, docker runner: cache volume), none is kept, and another host running a runner of the same pool keeps some. A directory on a shared mount counts as kept on every host that mounts it.</p>
<table><tr><th>Project</th>{{range .Hosts}}<th>{{.}}</th>{{end}}<th></th></tr>
{{range .Warm}}<tr><td>{{if .Link}}<a href="{{.Link}}">{{.Project}}</a>{{else}}{{.Project}}{{end}}</td>{{range .Cells}}<td>{{.}}</td>{{end}}<td class="warn">{{.Cold}}</td></tr>{{end}}</table>
{{if .WarmMore}}<p class="mut">{{.WarmMore}} not shown.</p>{{end}}{{end}}
{{if .Dups}}<h3>The same cache on several hosts</h3>
<table><tr><th>Cache</th><th>Kind</th><th class="n">Total</th><th>Per host</th></tr>
{{range .Dups}}<tr><td>{{.Identity}}</td><td>{{.Kind}}</td><td class="n">{{.Total}}</td><td>{{range $i, $h := .Hosts}}{{if $i}}<br>{{end}}{{$h}}{{end}}{{if .Shared}}<br><span class="mut">{{.Shared}}</span>{{end}}</td></tr>{{end}}</table>{{end}}
{{if .Runners}}<h3>Runner tokens</h3>
<table><tr><th>Runner</th><th>Name</th><th>Host</th><th class="n">Jobs, 7 d</th><th>Last job</th></tr>
{{range .Runners}}<tr><td>{{.Runner}}</td><td>{{.Name}}</td><td>{{.Host}}</td><td class="n">{{.Jobs}}</td><td>{{.Last}}</td></tr>{{end}}</table>{{end}}
{{if .Prewarm}}<h3>Pre-warmed base images</h3>
<table><tr><th>Host</th><th>Image</th><th>State</th><th>Last attempt</th></tr>
{{range .Prewarm}}<tr><td>{{.Host}}</td><td>{{.Image}}</td><td{{if .Bad}} class="warn"{{end}}>{{.State}}</td><td>{{.When}}</td></tr>{{end}}</table>{{end}}
{{end}}{{end}}
{{if .DBs}}<h2 id="databases">Warm databases</h2>
<p class="mut">A migrated database is a cache keyed by its migrations. A CI job that leases one gets a copy of the template in milliseconds; only the first job of a new key runs the migrations. Templates live in RAM (a tmpfs) and the idlest go first when RAM or the template limit is short; leases are dropped when released or past their TTL.</p>
{{range .DBs}}<h3>{{.Host}} <span class="mut">{{.Engine}}, {{.RAM}}</span></h3>
<p>{{.Rate}}.{{if .Note}} <span class="{{if .Bad}}warn{{end}}">{{.Note}}</span>{{end}}</p>
{{if .Templates}}<table><tr><th>Template key</th><th>Built by</th><th class="n">Size</th><th class="n">Build time</th><th>Built</th><th>Last lease</th><th class="n">Leases</th></tr>
{{range .Templates}}<tr><td>{{.Name}}</td><td>{{.Project}}</td><td class="n">{{.Size}}</td><td class="n">{{.Build}}</td><td>{{.Built}}</td><td>{{.Last}}</td><td class="n">{{.Leases}}</td></tr>{{end}}</table>{{else}}<p class="mut">No template kept.</p>{{end}}
{{if .Leases}}<table><tr><th>Live lease</th><th>Project</th><th>Job</th><th class="n">Size</th><th class="n">TTL left</th></tr>
{{range .Leases}}<tr><td>{{.Name}}</td><td>{{.Project}}</td><td>{{.Holder}}</td><td class="n">{{.Size}}</td><td class="n">{{.Left}}</td></tr>{{end}}</table>{{end}}
{{if .Projects}}<table><tr><th>Project, 7 d</th><th class="n">Copies (hit)</th><th class="n">Avg copy</th><th class="n">Builds</th><th class="n">Avg build</th></tr>
{{range .Projects}}<tr><td>{{.Project}}</td><td class="n">{{.Hits}}</td><td class="n">{{.HitMS}}</td><td class="n">{{.Builds}}</td><td class="n">{{.BuildMS}}</td></tr>{{end}}</table>{{end}}
{{end}}{{end}}
{{if .BuildCache}}<h2 id="build-cache">Build cache</h2>
<p class="mut">The pool server's remote build cache: a CI job's build tool stores task outputs here and the next job, on any runner, takes them instead of running the task. One row per protocol. Entries and size are what is on disk now; hits, misses and stores count since the server started. Entries are kept per project and the oldest used go first when the disk is short.</p>
<table><tr><th>Protocol</th><th class="n">Entries</th><th class="n">Size</th><th class="n">Hits</th><th class="n">Misses</th><th class="n">Hit rate</th><th class="n">Stored</th><th class="n">Refused (too large)</th></tr>
{{range .BuildCache}}<tr><td>{{.Proto}}</td><td class="n">{{.Entries}}</td><td class="n">{{.Size}}</td><td class="n">{{.Hits}}</td><td class="n">{{.Misses}}</td><td class="n">{{.Rate}}</td><td class="n">{{.Puts}}</td><td class="n">{{.Rejected}}</td></tr>{{end}}</table>{{end}}
{{if .Skipped}}<h2 id="skipped">Skipped steps</h2>
<p class="mut">Steps run through <code>silo memo</code> that were skipped because the same project had already passed them on exactly the same inputs. A miss is a lookup that found nothing, so the step ran. Minutes saved are the recorded run times of the skipped runs.</p>
<table><tr><th>Project</th><th class="n">Hits</th><th class="n">Misses</th><th class="n">Minutes saved</th><th>Last hit</th></tr>
{{range .Skipped}}<tr><td>{{.Project}}</td><td class="n">{{.Hits}}</td><td class="n">{{.Misses}}</td><td class="n">{{.Minutes}}</td><td>{{.Last}}</td></tr>{{end}}</table>{{end}}
</body></html>
`))
