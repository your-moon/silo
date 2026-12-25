package report

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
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
	Cells         []warmCellView // one per host column
	Cold          string
}

// warmCellView is a project on one host: what is kept, and under it how much it ran there.
type warmCellView struct {
	Kept, Note string
	Jobs       int
}

// poolView is one pool of a project's runners: a heading and one line per runner.
type poolView struct {
	Heading string
	Lines   []runnerLine
}

type runnerLine struct {
	Runner, Host string
	Jobs, Failed int
	P50S, P90S   float64 // seconds, meaningful with HasDur
	HasDur       bool
	Left, Width  float64 // p50 and the distance to p90, percent of the page's shared log scale
	Slow         bool
}

// slowView is one project's "slower on" note, listed at the top of the CI page.
type slowView struct{ Project, Link, Note string }

type projView struct {
	Project, Link string
	Jobs, Failed  int
	Pools         []poolView
	JobNames      []jobNameView // the slowest first, filled by NameJobs
	NamesMore     int
	Evicted       []string // per host: "ci-1: its caches evicted 3 times (1.2 GiB)"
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
	Hosts    []string // columns of the warmth and project tables
	Dups     []dupView
	Warm     []warmView
	WarmMore string
	Projects []projView
	Slow     []slowView
	ProjMore string

	Slowed     []slowedView // filled by NameJobs
	SlowedMore int

	Runners   []runnerView
	HostLines []hostCI
	Prewarm   []prewarmView
	Any       bool
}

// buildCacheProjRow is one protocol of one project's build cache. Project is its path, with " (branch)" behind it for
// what its other branches and merge requests stored, or the store's own name for it when no job on record says the path.
type buildCacheProjRow struct {
	Project, Link string

	Proto, Entries, Size, Hits, Misses, Rate, Puts, Rejected string
}

var cacheNamespace = regexp.MustCompile(`^p([0-9]+)(_branch)?$`)

// namespaceProject is the GitLab project a build cache namespace belongs to, 0 for a name that is not one of a project.
func namespaceProject(ns string) (id int64, branch bool) {
	m := cacheNamespace.FindStringSubmatch(ns)
	if m == nil {
		return 0, false
	}
	id, _ = strconv.ParseInt(m[1], 10, 64)
	return id, m[2] != ""
}

func buildCacheProjects(in []buildcache.ProjectStats, hd []ci.HostData, gitlabURL string) []buildCacheProjRow {
	paths := map[int64]string{}
	seen := map[int64]time.Time{}
	see := func(id int64, path string, t time.Time) { // the newest job knows the name of a project that was renamed
		if id > 0 && path != "" && (paths[id] == "" || t.After(seen[id])) {
			paths[id], seen[id] = path, t
		}
	}
	for _, h := range hd {
		for _, j := range h.Jobs {
			see(j.ProjectID, j.Project, j.Time)
		}
		for _, j := range h.Running {
			see(j.ProjectID, j.Project, j.Time)
		}
	}
	in = slices.Clone(in)
	slices.SortStableFunc(in, func(a, b buildcache.ProjectStats) int { return cmp.Compare(b.Bytes, a.Bytes) })
	var out []buildCacheProjRow
	for _, p := range in {
		id, branch := namespaceProject(p.Namespace)
		r := buildCacheProjRow{Project: p.Namespace, Link: projLink(gitlabURL, id), Proto: p.Proto, Entries: fmt.Sprint(p.Entries), Size: units.Human(p.Bytes),
			Hits: fmt.Sprint(p.Hits), Misses: fmt.Sprint(p.Misses), Puts: fmt.Sprint(p.Puts), Rejected: fmt.Sprint(p.Rejected),
			Rate: fmt.Sprintf("%.0f%%", 100*buildcache.ProtoStats{Hits: p.Hits, Misses: p.Misses}.HitRate())}
		if path := paths[id]; path != "" {
			if r.Project = path; branch {
				r.Project += " (branch)"
			}
		}
		out = append(out, r)
	}
	return out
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
		for _, p := range r.Pools {
			pv := poolView{Heading: "pool " + p.Pool}
			if p.Pool == "" {
				pv.Heading = "in no pool (not compared)"
			}
			for _, rs := range p.Runners {
				l := runnerLine{Runner: rs.Runner, Host: rs.Host, Jobs: rs.Jobs, Failed: rs.Failed, HasDur: rs.HasDur,
					Slow: p.Slow != "" && rs.Runner == p.SlowRunner && rs.Host == p.SlowHost, P50S: rs.P50, P90S: rs.P90}
				pv.Lines = append(pv.Lines, l)
			}
			if p.Slow != "" {
				pg.Slow = append(pg.Slow, slowView{Project: v.Project, Link: v.Link, Note: p.Slow})
			}
			v.Pools = append(v.Pools, pv)
		}
		for _, h := range r.Hosts {
			v.Evicted = append(v.Evicted, fmt.Sprintf("%s: its caches evicted %d times (%s)", h.Host, h.Evictions, units.Human(h.EvictedBytes)))
		}
		pg.Projects = append(pg.Projects, v)
	}
	scaleRanges(pg.Projects)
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
			line.Evictions, line.Shared = countBytes(total, bytes), countBytes(shared, sharedBytes)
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

// scaleRanges places every runner's p50 and p90 on one log scale from a second to the slowest p90 of the page:
// jobs run from seconds to an hour, and on a linear scale all but the slowest project would sit at the left edge.
func scaleRanges(ps []projView) {
	top := 1.0
	each := func(f func(*runnerLine)) {
		for i := range ps {
			for j := range ps[i].Pools {
				for k := range ps[i].Pools[j].Lines {
					f(&ps[i].Pools[j].Lines[k])
				}
			}
		}
	}
	each(func(l *runnerLine) { top = max(top, l.P90S) })
	pos := func(s float64) float64 {
		if top <= 1 {
			return 0
		}
		return clampPct(100 * math.Log(max(s, 1)) / math.Log(top))
	}
	each(func(l *runnerLine) { l.Left = pos(l.P50S); l.Width = max(0, pos(l.P90S)-l.Left) })
}

func countBytes(n int, bytes int64) string {
	if n == 0 {
		return "0"
	}
	return fmt.Sprintf("%d (%s)", n, units.Human(bytes))
}

func warmCell(c ci.WarmCell, now time.Time) warmCellView {
	v := warmCellView{Jobs: c.Jobs}
	if !c.Warm() && c.Jobs == 0 {
		return v
	}
	v.Note = fmt.Sprintf("%d jobs", c.Jobs)
	if c.Jobs == 1 {
		v.Note = "1 job"
	}
	switch {
	case c.Warm():
		var kept []string
		if c.Checkout > 0 {
			kept = append(kept, "checkout "+units.Human(c.Checkout))
		}
		if c.Cache > 0 {
			kept = append(kept, "cache "+units.Human(c.Cache))
		}
		v.Kept = strings.Join(kept, ", ")
		v.Note += ", used " + ago(c.LastUsed, now)
	case c.CheckoutUnknown:
		v.Note += ", checkout list not measured yet"
	}
	return v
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
