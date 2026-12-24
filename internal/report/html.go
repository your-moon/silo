package report

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/topo"
	"github.com/your-moon/silo/internal/units"
)

type row struct {
	Name, Kind, Owner, Size, Age, Prev, Week, Cost, Why string
	Bytes                                               int64
	Delta                                               int64
	Link                                                string
	SizeNote, AgeNote                                   string  // the remark that came with the size or the age
	Share                                               float64 // percent of the largest item of its table
}

type diskView struct {
	Mount, FS, Used, Size, Free string
	Pct                         float64
	Delta                       string
	Rate24h, Rate7d, DaysFull   string
	Keeps, Evicted              string // "keeps >= 10.0 GiB free (largest burst 2.0 GiB)", "4.0 GiB (>=7d 4.0 GiB)" or "none"
	Below                       bool
	Meter                       meter
	Chart                       *chart
	Top                         []row
}

type ownerRow struct {
	Owner, Link, Total, Max, Over, Rate string
	Flag                                bool
	HasMax                              bool
	Share                               float64 // percent of the budget, at most 100
}

type budgetPlanView struct {
	Owner, Total, Max, Need, Reclaim, Gap string
	Reachable                             bool
	Picked                                []row
}

type planView struct {
	Mount, Need, Reclaim string
	Pct, Projected       float64
	Keeps                string
	Over, Reachable      bool
	Gap                  string
	Picked               []row
	Protected            int
	ProtectedSize        string
}

type hostPage struct {
	Host, When, Age string
	Stale           bool
	Target          float64
	Disks           []diskView
	Owners          []ownerRow
	OwnersMore      string // "48 more owners, 120.0 GiB total" when the table was capped
	Alerts          []alertView
	Items           []row
	Growers         []row
	Orphans         []row
	Plans           []planView
	BudgetPlans     []budgetPlanView
	Warns           []string
	NoHistory       bool
	Partial         bool
	HasInsight      bool
	Anchor          string
	HasCheck        bool
	CheckText       string
	CheckBad        bool
	HasCleanup      bool
	CleanupWhen     string // "3h ago"
	CleanupSummary  string // "12.0 GiB freed, 5 done, 0 skipped, 0 failed"
	CleanupFailed   bool
	CleanupActions  []string

	Hardware string // "physical" | "guest of X (disk file ...)" | "backs Y (...)"; empty without topology

	HasAgent     bool
	Version      string
	VersionDrift bool   // differs from the pool server's version
	ConfigSrc    string // server | last-good | local
	ConfigSHA    string // first 12 hex
	ConfigWarn   bool   // not the server's config although one is expected, or a config was refused
	Mode         string
	Auth         string   // "host token" | "legacy token" | "revoked" | ""
	Notes        []string // new host, legacy token, config refused, clean root not in sandbox ...
}

// Cleanup describes the host's last cleanup for the pool table cell.
func (h hostPage) Cleanup() string {
	if !h.HasCleanup {
		return "none yet"
	}
	return h.CleanupWhen + " ago, " + h.CleanupSummary
}

// HostPage is one host: its disks, cleanup, owners and what grows.
type HostPage struct{ hostPage }

type serviceView struct {
	Name, Kind, Host, Where, Size, Rate, UsedBy string
}

// Opts adds what only a pool or a configured run knows. The zero value gives
// the plain v1 report.
type Opts struct {
	Insight *insight.Host
	GitLab  string // gitlab_url: link GitLab project ids to its web UI; empty = no project links

	ServerVersion string              // the pool server's build: a host on another version is flagged
	Meta          map[string]HostMeta // by host name, what only the server knows about each host
	FleetNotice   string              // fleet.yaml refused: shown on top of the pool page
	Topo          *topo.View          // shared hardware and services, from the pool server
}

// HostMeta is what the pool server knows about a host beyond its snapshots.
type HostMeta struct {
	Joined  bool // has its own token (is in hosts.json)
	Legacy  bool // pushes with the shared token and is not joined
	Revoked bool
	NewHost bool // fleet.yaml exists and does not list it
}

// maxOwnerRows is how many owners the host page lists in "Owners against budget" besides the enforced ones.
const maxOwnerRows = 12

// capOwners keeps the n largest owners (st is largest first) plus every owner with an enforced budget, and
// says how many it left out and how many bytes they hold.
func capOwners(st []insight.OwnerInfo, n int) (shown []insight.OwnerInfo, more int, moreTotal int64) {
	for i, s := range st {
		if i < n || s.Enforced {
			shown = append(shown, s)
			continue
		}
		more++
		moreTotal += s.Total
	}
	return shown, more, moreTotal
}

// projectURL is the GitLab web address of project id under base (gitlab_url of fleet.yaml). Without a base
// there is no link: names render as plain text.
func projectURL(base, id string) string {
	if base == "" || id == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/projects/" + id
}

func projectLink(base string, it scan.Item) string {
	return projectURL(base, scan.ProjectID(it))
}

func toRow(v View, it scan.Item, now time.Time, base string) row {
	g := v.Growth(it)
	d := g.Vs7d
	if !d.Known {
		d = g.VsPrev
	}
	r := row{Name: it.Name, Kind: kindLabel(it), Owner: it.Owner, Size: sizeText(it, now), Age: ageOf(it, now),
		Prev: FmtChange(g.VsPrev), Week: FmtChange(g.Vs7d), Bytes: it.Size, Delta: d.Delta}
	r.Link = projectLink(base, it)
	r.Size, r.SizeNote = splitNote(r.Size)
	r.Age, r.AgeNote = splitNote(r.Age)
	return r
}

// pickRow is one proposed pick: bucket picks show their own bytes and label.
func pickRow(v View, c plan.Candidate, now time.Time, base string) row {
	r := toRow(v, c.Item, now, base)
	r.Cost, r.Why = c.Cost, c.Why
	if c.Cutoff > 0 {
		r.Name, r.Size, r.SizeNote = c.Title(), units.Human(c.Reclaim), ""
	}
	return r
}

// KeepsText is the per-disk headroom line.
func KeepsText(h plan.Headroom) string {
	if h.Guest > 0 {
		note := h.GuestNote
		if note == "" {
			note = "guests may still grow " + units.Human(h.Guest)
		}
		return fmt.Sprintf("keeps >= %s free (own %s + %s; largest burst %s)", units.Human(h.Keep), units.Human(h.Own), note, units.Human(h.Burst))
	}
	return fmt.Sprintf("keeps >= %s free (largest burst %s)", units.Human(h.Keep), units.Human(h.Burst))
}

// BucketsText lists evicted bytes by idle bucket, oldest first; hours 0 is a whole item.
func BucketsText(by map[int]int64) string {
	var hs []int
	for h := range by {
		hs = append(hs, h)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(hs)))
	var parts []string
	for _, h := range hs {
		label := "whole"
		switch {
		case h == 0:
		case h%24 == 0:
			label = fmt.Sprintf(">=%dd", h/24)
		default:
			label = fmt.Sprintf(">=%dh", h)
		}
		parts = append(parts, label+" "+units.Human(by[h]))
	}
	return strings.Join(parts, ", ")
}

func (hp *hostPage) fillAgent(snap *scan.Snapshot, o Opts) {
	if a := snap.Agent; a != nil {
		hp.HasAgent = true
		hp.Version, hp.ConfigSrc, hp.Mode = a.Version, a.ConfigSource, a.Mode
		if len(a.ConfigSHA) > 12 {
			hp.ConfigSHA = a.ConfigSHA[:12]
		} else {
			hp.ConfigSHA = a.ConfigSHA
		}
		hp.ConfigWarn = a.ConfigNote != "" || a.ConfigError != ""
		hp.VersionDrift = o.ServerVersion != "" && a.Version != "" && a.Version != o.ServerVersion
		if hp.VersionDrift {
			hp.Notes = append(hp.Notes, "silo "+a.Version+" differs from the server's "+o.ServerVersion+": run deploy/rollout.sh")
		}
		if a.ConfigError != "" {
			hp.Notes = append(hp.Notes, a.ConfigError+"; last good config kept")
		}
		if a.ConfigNote != "" {
			hp.Notes = append(hp.Notes, "config from "+a.ConfigSource+": "+a.ConfigNote)
		}
		for _, p := range a.SandboxProblems {
			hp.Notes = append(hp.Notes, p)
		}
	} else if o.ServerVersion != "" {
		hp.Notes = append(hp.Notes, "no version reported: this host runs an older silo")
		hp.VersionDrift = true
	}
	if m, ok := o.Meta[snap.Host]; ok {
		switch {
		case m.Revoked:
			hp.Auth = "revoked"
			hp.Notes = append(hp.Notes, "token revoked: the host cannot push; join it again with --force")
		case m.Legacy:
			hp.Auth = "legacy token"
			hp.Notes = append(hp.Notes, "legacy token: run the join command on this host to give it its own token")
		case m.Joined:
			hp.Auth = "host token"
		}
		if m.NewHost {
			hp.Notes = append(hp.Notes, "new host: observe mode until listed in fleet.yaml")
		}
	}
}

func perDay(n float64, ok bool) string {
	if !ok {
		return "not enough history"
	}
	return units.Signed(int64(n)) + "/day"
}

func buildHost(v View, p plan.Plan, target float64, o Opts, now time.Time) hostPage {
	hp := hostPage{Host: v.Snap.Host, When: now.Local().Format("2006-01-02 15:04 MST"), Target: target,
		Warns: v.Snap.Warns, NoHistory: v.Prev == nil, Partial: v.Snap.Partial, Anchor: v.Snap.Host}
	in := o.Insight
	if la := v.Snap.LastApply; la != nil {
		ago := v.Snap.Time.Sub(la.Time)
		if in != nil {
			ago = in.Age + ago
		}
		hp.HasCleanup = true
		hp.CleanupWhen = plan.Age(ago)
		hp.CleanupSummary = fmt.Sprintf("%s freed, %d done, %d skipped, %d failed", units.Human(la.FreedBytes), la.Done, la.Skipped, la.Failed)
		hp.CleanupFailed = la.Failed > 0
		hp.CleanupActions = la.Actions
	}
	if lc := v.Snap.LastCheck; lc != nil {
		ago := v.Snap.Time.Sub(lc.Time)
		if in != nil {
			ago += in.Age
		}
		hp.HasCheck, hp.CheckText, hp.CheckBad = true, CheckText(lc, ago), CheckBad(lc)
	}
	hp.fillAgent(v.Snap, o)
	if o.Topo != nil {
		if hw, ok := o.Topo.Hardware[v.Snap.Host]; ok {
			hp.Hardware = hw.Text()
		}
	}
	if in != nil {
		hp.HasInsight = true
		hp.Age = plan.Age(in.Age)
		if in.Skew > MaxClockSkew || in.Skew < -MaxClockSkew {
			hp.Notes = append(hp.Notes, "this host's clock is "+skewText(in.Skew)+" off the server's: its scan times are wrong, the server's receive time is used for staleness")
		}
		for _, a := range in.Alerts {
			hp.Alerts = append(hp.Alerts, newAlert("", a))
			if a.Key == in.Name+"/stale" {
				hp.Stale = true
			}
		}
	}
	for _, d := range v.Snap.Disks {
		items := v.ItemsOn(d.Mount)
		if len(items) == 0 && d.UsedPct() < 50 {
			continue
		}
		dv := diskView{Mount: d.Mount, FS: d.FS, Used: units.Human(d.Used), Size: units.Human(d.Size), Free: units.Human(d.Free), Pct: d.UsedPct()}
		var keep int64
		hasKeep := false
		for _, dp := range p.Disks {
			if dp.Disk.Mount == d.Mount && dp.Headroom != nil {
				dv.Keeps, dv.Below = KeepsText(*dp.Headroom), d.Free < dp.Headroom.Keep
				keep, hasKeep = dp.Headroom.Keep, true
			}
		}
		dv.Meter = newMeter(d.Used, d.Free, keep, hasKeep)
		if in != nil {
			dv.Chart = newChart(in.DiskPts[d.Mount], d.Used, d.Free, keep, hasKeep)
		}
		if total, by := scan.EvictedByMount(v.Snap.Evictions, d.Mount); total > 0 {
			dv.Evicted = units.Human(total) + " (" + BucketsText(by) + ")"
		} else if len(v.Snap.Evictions) > 0 || dv.Keeps != "" {
			dv.Evicted = "none"
		}
		if x, ok := state.DiskDelta(d, v.Prev); ok {
			dv.Delta = units.Signed(x) + " since previous scan"
		}
		if in != nil {
			for _, di := range in.Disks {
				if di.Disk.Mount != d.Mount {
					continue
				}
				dv.Rate24h, dv.Rate7d = perDay(di.F.Rate24h, di.F.Has24h), perDay(di.F.Rate7d, di.F.Has7d)
				dv.DaysFull = "none"
				if di.F.HasDaysFull {
					dv.DaysFull = fmt.Sprintf("%.1f days", di.F.DaysFull)
				}
			}
		}
		for i, it := range items {
			if i >= 15 {
				break
			}
			r := toRow(v, it, now, o.GitLab)
			if items[0].Size > 0 { // largest first
				r.Share = clampPct(100 * float64(it.Size) / float64(items[0].Size))
			}
			dv.Top = append(dv.Top, r)
		}
		hp.Disks = append(hp.Disks, dv)
	}
	if in != nil {
		shown, more, moreTotal := capOwners(in.Owners, maxOwnerRows)
		if more > 0 {
			hp.OwnersMore = fmt.Sprintf("%d more owners, %s total", more, units.Human(moreTotal))
		}
		for _, ow := range shown {
			r := ownerRow{Owner: ow.Owner, Total: units.Human(ow.Total), Max: "-", Over: "", Rate: perDay(ow.Rate7d, ow.HasRate), Flag: ow.Over > 0 && ow.Enforced}
			if ow.HasMax {
				r.Max, r.HasMax = units.Human(ow.Max), true
				if ow.Max > 0 {
					r.Share = clampPct(100 * float64(ow.Total) / float64(ow.Max))
				}
				if !ow.Enforced {
					r.Max += " (not enforced)"
				}
			}
			switch {
			case ow.Over > 0 && ow.Enforced:
				r.Over = "over by " + units.Human(ow.Over)
			case ow.Over > 0:
				r.Over = "above budget by " + units.Human(ow.Over)
			}
			if o.GitLab != "" {
				for _, it := range v.Snap.Items {
					if it.Owner == ow.Owner && projectLink(o.GitLab, it) != "" {
						r.Link = projectLink(o.GitLab, it)
						break
					}
				}
			}
			hp.Owners = append(hp.Owners, r)
		}
	}
	var all, orphans []row
	for _, it := range v.Snap.Items {
		r := toRow(v, it, now, o.GitLab)
		if it.Service != "" { // shared services have their own table and are nobody's leftovers
			continue
		}
		if r.Delta > 0 && (v.Growth(it).Vs7d.Known || v.Growth(it).VsPrev.Known) {
			all = append(all, r)
		}
		if it.Dangling && it.Size > 0 {
			orphans = append(orphans, r)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Delta > all[j].Delta })
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Bytes > orphans[j].Bytes })
	hp.Growers = head(all, 10)
	hp.Orphans = head(orphans, 15)
	for _, dp := range p.Disks {
		keeps := ""
		if dp.Headroom != nil {
			keeps = KeepsText(*dp.Headroom)
		}
		pv := planView{Keeps: keeps, Mount: dp.Disk.Mount, Need: units.Human(dp.Need), Reclaim: units.Human(dp.Reclaim), Pct: dp.Disk.UsedPct(),
			Projected: dp.ProjectedPct, Over: dp.Over, Reachable: dp.Reachable, Gap: units.Human(dp.Gap), Protected: len(dp.Protected)}
		var ps int64
		for _, e := range dp.Protected {
			ps += e.Item.Size
		}
		pv.ProtectedSize = units.Human(ps)
		for _, c := range Collapse(dp.Picked, now) {
			pv.Picked = append(pv.Picked, pickRow(v, c, now, o.GitLab))
		}
		hp.Plans = append(hp.Plans, pv)
	}
	for _, bp := range p.Budgets {
		bv := budgetPlanView{Owner: bp.Owner, Total: units.Human(bp.Total), Max: units.Human(bp.Max), Need: units.Human(bp.Need),
			Reclaim: units.Human(bp.Reclaim), Gap: units.Human(bp.Gap), Reachable: bp.Reachable}
		for _, c := range Collapse(bp.Picked, now) {
			bv.Picked = append(bv.Picked, pickRow(v, c, now, o.GitLab))
		}
		hp.BudgetPlans = append(hp.BudgetPlans, bv)
	}
	return hp
}

// Host builds the page of one host.
func Host(v View, p plan.Plan, target float64, o Opts) HostPage {
	return HostPage{buildHost(v, p, target, o, v.Snap.Time)}
}

// HTML writes the one-host report: the page of that host as one file with no script, to keep or to send.
func HTML(w io.Writer, v View, p plan.Plan, target float64, o Opts) error {
	return ui.ExecuteTemplate(w, "host", Host(v, p, target, o))
}

func head(r []row, n int) []row {
	if len(r) > n {
		return r[:n]
	}
	return r
}
