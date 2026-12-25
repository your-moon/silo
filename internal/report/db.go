package report

import (
	"fmt"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

type dbTplView struct{ Name, Project, Size, Built, Last, Leases, Build string }
type dbLeaseView struct{ Name, Project, Holder, Size, Left string }
type dbProjView struct{ Project, Hits, Builds, HitMS, BuildMS string }

type dbHostView struct {
	Host, Engine, RAM, Rate, Note string
	Bad                           bool
	Templates                     []dbTplView
	Leases                        []dbLeaseView
	Projects                      []dbProjView
}

// dbViews is the "Warm databases" section: every host that runs the engine daemon (its snapshot carries the
// status), with the templates it keeps, the live leases and how often a lease was a copy rather than a build.
func dbViews(hd []ci.HostData, now time.Time) []dbHostView {
	var out []dbHostView
	for _, h := range hd {
		if h.Snap == nil || h.Snap.DB == nil {
			continue
		}
		d := h.Snap.DB
		v := dbHostView{Host: h.Name, Engine: d.Engine, Rate: "no lease in the last 7 days"}
		v.RAM = fmt.Sprintf("%s of %s", units.Human(d.Used), units.Human(d.TmpfsCap))
		if n := d.Hits + d.Builds; n > 0 {
			v.Rate = fmt.Sprintf("%.0f%% of %d leases were a copy of a template (%d hit, %d built)", 100*float64(d.Hits)/float64(n), n, d.Hits, d.Builds)
		}
		switch age := dbSilence(h, now); {
		case !d.Running:
			v.Note, v.Bad = "the engine did not answer: "+d.Note, true
		case age > scan.DBStaleAfter:
			v.Note, v.Bad = "the database daemon has not reported for "+plan.Age(age)+": is silo db serve running?", true
		}
		tpls := append([]scan.DBTemplate(nil), d.Templates...)
		sort.Slice(tpls, func(i, j int) bool { return tpls[i].Name < tpls[j].Name })
		for _, t := range tpls {
			last := "never leased"
			if !t.LastLease.IsZero() {
				last = ago(t.LastLease, now)
			}
			v.Templates = append(v.Templates, dbTplView{Name: t.Key, Project: orDash(t.Project), Size: units.Human(t.Size), Built: ago(t.BuiltAt, now), Last: last,
				Leases: fmt.Sprint(t.Leases), Build: (time.Duration(t.BuildMS) * time.Millisecond).Round(time.Millisecond).String()})
		}
		for _, l := range d.Leases {
			left := "expired"
			if l.Expires.After(now) {
				left = plan.Age(l.Expires.Sub(now))
			}
			v.Leases = append(v.Leases, dbLeaseView{Name: l.Name, Project: orDash(l.Project), Holder: orDash(l.Holder), Size: units.Human(l.Size), Left: left})
		}
		for _, p := range d.Projects {
			pv := dbProjView{Project: orDash(p.Project), Hits: fmt.Sprint(p.Hits), Builds: fmt.Sprint(p.Builds), HitMS: "-", BuildMS: "-"}
			if p.Hits > 0 {
				pv.HitMS = fmt.Sprintf("%.0f ms", p.HitAvgMS)
			}
			if p.Builds > 0 {
				pv.BuildMS = (time.Duration(p.BuildAvgMS) * time.Millisecond).Round(time.Millisecond).String()
			}
			v.Projects = append(v.Projects, pv)
		}
		out = append(out, v)
	}
	return out
}

// dbSilence is how long the database daemon had said nothing when its host last told us about it. A status that came
// with the scan is as old as the scan by now, whatever the daemon does, so it is measured against the scan's own time.
// One that came after the scan did is from the pulse, which is there every minute: it is measured against now, or
// against the last pulse when those stopped (a host that is away says nothing about its daemon).
func dbSilence(h ci.HostData, now time.Time) time.Duration {
	d := h.Snap.DB
	if !d.Time.After(h.Snap.SeenAt()) { // SeenAt, not Time: a scan takes minutes and reads the status at its end
		return h.Snap.Time.Sub(d.Time)
	}
	if !h.Pulse.IsZero() && h.Pulse.Before(now) {
		return h.Pulse.Sub(d.Time)
	}
	return now.Sub(d.Time)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
