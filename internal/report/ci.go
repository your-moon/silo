package report

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// Rows each CI table shows before it says how many more there are.
const (
	maxDupRows  = 15
	maxWarmRows = 25
	maxProjRows = 25
)

type dupView struct {
	Identity, Kind, Total string
	Hosts                 []string // "ci-1 28.8 GiB, used 3h ago"
	Shared                string   // "ci-2 sees the same bytes through a shared mount (not counted)"
}

type warmView struct {
	Project, Link string
	Cells         []string // one per host column
	Cold          string
}

// poolView is one pool of a project's runners: a heading and one line per runner.
type poolView struct {
	Heading string
	Lines   []string // "ci-1-shared (ci-1): 33 jobs, p50 6 s, p90 1 min 42 s"
}

type projView struct {
	Project, Link string
	Jobs, Failed  int
	Pools         []poolView
	Evicted       []string // per host: "ci-1: its caches evicted 3 times (1.2 GiB)"
	Note          string   // the "slower" notes, one per pool that has one
}

type runnerView struct{ Runner, Name, Host, Jobs, Last string }

type hostCI struct {
	Host, Jobs, Evictions, Shared, Note string
	Bad                                 bool
}

type prewarmView struct {
	Host, Image, State, When string
	Bad                      bool
}

type ciPage struct {
	Hosts     []string // columns of the warmth and project tables
	Dups      []dupView
	Warm      []warmView
	WarmMore  string
	Projects  []projView
	ProjMore  string
	Runners   []runnerView
	HostLines []hostCI
	Prewarm   []prewarmView
	Any       bool
}

func projLink(base string, id int64) string {
	if id <= 0 {
		return ""
	}
	return projectURL(base, strconv.FormatInt(id, 10))
}

// buildCI computes the CI speed section: the same cache on several hosts, the warmth map, per project job
// times per host with the evictions that hit its caches, runner tokens and the pre-warmed images.
func buildCI(hd []ci.HostData, prewarmCfg map[string][]string, pools map[string][]string, gitlabURL string, now time.Time) ciPage {
	pg := ciPage{}
	if len(hd) == 0 {
		return pg
	}
	for _, h := range hd {
		pg.Hosts = append(pg.Hosts, h.Name)
	}
	for i, g := range ci.Duplicates(hd) {
		if i == maxDupRows {
			break
		}
		v := dupView{Identity: g.Identity, Kind: g.Kind, Total: units.Human(g.Total)}
		for _, h := range g.Hosts {
			v.Hosts = append(v.Hosts, fmt.Sprintf("%s %s, used %s", h.Host, units.Human(h.Bytes), ago(h.LastUsed, now)))
		}
		if len(g.Shared) > 0 {
			v.Shared = fmt.Sprintf("%s sees the same bytes through a shared mount (not counted again)", joinHosts(g.Shared))
		}
		pg.Dups = append(pg.Dups, v)
	}
	warm := ci.Warmth(hd, now, ci.Window, pools)
	for i, r := range warm {
		if i == maxWarmRows {
			pg.WarmMore = fmt.Sprintf("%d more projects", len(warm)-maxWarmRows)
			break
		}
		v := warmView{Project: r.Project, Link: projLink(gitlabURL, r.ProjectID)}
		for _, c := range r.Cells {
			v.Cells = append(v.Cells, warmCell(c, now))
		}
		var cold []string
		for _, c := range r.Cold {
			cold = append(cold, fmt.Sprintf("%s (%s)", c.Host, c.Kind))
		}
		if len(cold) > 0 {
			v.Cold = "cold on " + strings.Join(cold, ", ")
		}
		pg.Warm = append(pg.Warm, v)
	}
	projs := ci.Projects(hd, now, ci.Window, pools)
	for i, r := range projs {
		if i == maxProjRows {
			pg.ProjMore = fmt.Sprintf("%d more projects", len(projs)-maxProjRows)
			break
		}
		v := projView{Project: r.Project, Link: projLink(gitlabURL, r.ProjectID), Jobs: r.Jobs, Failed: r.Failed}
		var notes []string
		for _, p := range r.Pools {
			pv := poolView{Heading: "pool " + p.Pool}
			if p.Pool == "" {
				pv.Heading = "in no pool (not compared)"
			}
			for _, rs := range p.Runners {
				c := fmt.Sprintf("%s (%s): %d jobs", rs.Runner, rs.Host, rs.Jobs)
				if rs.HasDur {
					c += fmt.Sprintf(", p50 %s, p90 %s", ci.Secs(rs.P50), ci.Secs(rs.P90))
				}
				if rs.Failed > 0 {
					c += fmt.Sprintf(", %d failed", rs.Failed)
				}
				pv.Lines = append(pv.Lines, c)
			}
			if p.Slow != "" {
				notes = append(notes, p.Pool+": "+p.Slow)
			}
			v.Pools = append(v.Pools, pv)
		}
		for _, h := range r.Hosts {
			v.Evicted = append(v.Evicted, fmt.Sprintf("%s: its caches evicted %d times (%s)", h.Host, h.Evictions, units.Human(h.EvictedBytes)))
		}
		v.Note = strings.Join(notes, "; ")
		pg.Projects = append(pg.Projects, v)
	}
	for _, r := range ci.Runners(hd, now, ci.Window) {
		pg.Runners = append(pg.Runners, runnerView{Runner: r.Runner, Name: r.Name, Host: r.Host, Jobs: strconv.Itoa(r.Jobs), Last: ago(r.Last, now)})
	}
	for _, h := range hd {
		line := hostCI{Host: h.Name}
		n := 0
		for _, j := range h.Jobs {
			if now.Sub(j.Time) <= ci.Window {
				n++
			}
		}
		line.Jobs = strconv.Itoa(n)
		if h.Snap != nil {
			total, bytes, shared, sharedBytes := 0, int64(0), 0, int64(0)
			for _, e := range h.Snap.Evictions {
				if now.Sub(e.Time) <= ci.Window {
					total++
					bytes += e.Bytes
				}
			}
			shared, sharedBytes = ci.SharedEvictions(h.Snap.Evictions, now, ci.Window)
			line.Evictions = fmt.Sprintf("%d (%s)", total, units.Human(bytes))
			line.Shared = fmt.Sprintf("%d (%s)", shared, units.Human(sharedBytes))
			if h.Snap.JobsNote != "" {
				line.Note, line.Bad = "job durations unavailable: "+h.Snap.JobsNote, true
			}
		}
		if line.Note == "" && n == 0 {
			line.Note = "no finished jobs on record yet"
		}
		pg.HostLines = append(pg.HostLines, line)
	}
	pg.Prewarm = prewarmViews(hd, prewarmCfg, now)
	pg.Any = len(pg.Dups)+len(pg.Warm)+len(pg.Projects)+len(pg.Runners)+len(pg.Prewarm) > 0 || len(pg.HostLines) > 0
	return pg
}

func warmCell(c ci.WarmCell, now time.Time) string {
	if !c.Warm() && c.Jobs == 0 {
		return "-"
	}
	s := fmt.Sprintf("%d jobs", c.Jobs)
	if c.Warm() {
		s += fmt.Sprintf(", used %s, checkout %s, cache %s", ago(c.LastUsed, now), units.Human(c.Checkout), units.Human(c.Cache))
	} else {
		s += ", nothing kept"
		if c.CheckoutUnknown {
			s += " (checkout list not measured yet)"
		}
	}
	return s
}

func ago(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return plan.Age(now.Sub(t)) + " ago"
}

func joinHosts(hs []string) string {
	sorted := append([]string(nil), hs...)
	sort.Strings(sorted)
	out := ""
	for i, h := range sorted {
		if i > 0 {
			out += ", "
		}
		out += h
	}
	return out
}

// prewarmViews: for each host with pre-warm images configured, every image with the newest attempt on record.
func prewarmViews(hd []ci.HostData, cfg map[string][]string, now time.Time) []prewarmView {
	var out []prewarmView
	for _, h := range hd {
		for _, img := range cfg[h.Name] {
			v := prewarmView{Host: h.Name, Image: img, State: "no attempt on record (present, or waiting for an idle cycle)"}
			if h.Snap != nil {
				for _, it := range h.Snap.Items {
					if it.Kind != scan.KindImage {
						continue
					}
					for _, ref := range append([]string{it.Ref}, it.Tags...) {
						if config.NormalizeImage(ref) == config.NormalizeImage(img) {
							v.State = "present"
						}
					}
				}
				var last *scan.PrewarmEntry
				for i := range h.Snap.Prewarm {
					e := &h.Snap.Prewarm[i]
					if config.NormalizeImage(e.Image) == config.NormalizeImage(img) && (last == nil || e.Time.After(last.Time)) {
						last = e
					}
				}
				if last != nil {
					v.When = ago(last.Time, now)
					switch last.Outcome {
					case scan.PrewarmFailed:
						v.State, v.Bad = "pull failed: "+last.Detail, true
					case scan.PrewarmWouldPull:
						v.State = "would pull (observe mode)"
					default:
						v.State = fmt.Sprintf("pulled in %.0f s", last.Seconds)
					}
				}
			}
			out = append(out, v)
		}
	}
	return out
}
