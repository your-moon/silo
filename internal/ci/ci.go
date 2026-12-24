// Package ci turns snapshots and recorded jobs into the CI-speed views of the pool page: the same cache on
// several hosts, which project is warm where, and how long each project's jobs take per host next to the
// evictions that hit its caches. Pure functions of their inputs.
package ci

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

// Window is how far back the job tables look.
const Window = 7 * 24 * time.Hour

// HostData is what one host contributes: its newest snapshot and the jobs the server has on record for it.
type HostData struct {
	Name string
	Snap *scan.Snapshot
	Jobs []jobs.Job

	// From a host that sends a pulse, and only while it does.
	Running []jobs.Taken
	Pulse   time.Time // when it last did, zero without one
}

// ---- duplicate caches ----

type DupHost struct {
	Host     string
	Bytes    int64
	LastUsed time.Time
}

// DupGroup is one cache that exists on several hosts: same fleet-wide identity and kind.
type DupGroup struct {
	Identity, Kind string
	Hosts          []DupHost // hosts holding their own copy, largest first
	Total          int64     // bytes of those copies
	Shared         []string  // hosts that see the same bytes through a shared mount: not counted again
}

// Duplicates groups directory caches by identity and kind across hosts. A copy on a shared mount (virtiofs)
// is another host's disk: it is listed under Shared and adds no bytes. Only caches seen on two or more hosts
// are returned, largest total first. Shared services are not caches of a host.
func Duplicates(hs []HostData) []DupGroup {
	type key struct{ id, kind string }
	groups := map[key]*DupGroup{}
	own := map[key]map[string]*DupHost{}
	shared := map[key]map[string]bool{}
	for _, h := range hs {
		if h.Snap == nil {
			continue
		}
		for _, it := range h.Snap.Items {
			if it.Kind != scan.KindDir || it.Service != "" || it.Identity == "" || it.Unmeasured {
				continue
			}
			k := key{it.Identity, it.Sub}
			g := groups[k]
			if g == nil {
				g = &DupGroup{Identity: it.Identity, Kind: it.Sub}
				groups[k], own[k], shared[k] = g, map[string]*DupHost{}, map[string]bool{}
			}
			if it.Remote != "" {
				shared[k][h.Name] = true
				continue
			}
			d := own[k][h.Name]
			if d == nil {
				d = &DupHost{Host: h.Name}
				own[k][h.Name] = d
			}
			d.Bytes += it.Size
			if it.LastUsed.After(d.LastUsed) {
				d.LastUsed = it.LastUsed
			}
		}
	}
	var out []DupGroup
	for k, g := range groups {
		for _, d := range own[k] {
			g.Hosts = append(g.Hosts, *d)
			g.Total += d.Bytes
		}
		for h := range shared[k] {
			if own[k][h] == nil {
				g.Shared = append(g.Shared, h)
			}
		}
		if len(g.Hosts)+len(g.Shared) < 2 {
			continue
		}
		sort.Slice(g.Hosts, func(i, j int) bool {
			if g.Hosts[i].Bytes != g.Hosts[j].Bytes {
				return g.Hosts[i].Bytes > g.Hosts[j].Bytes
			}
			return g.Hosts[i].Host < g.Hosts[j].Host
		})
		sort.Strings(g.Shared)
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Identity < out[j].Identity
	})
	return out
}

// ---- job statistics ----

// Percentile is the nearest-rank percentile of sorted (ascending); ok is false for no values.
func Percentile(sorted []float64, p float64) (v float64, ok bool) {
	if len(sorted) == 0 {
		return 0, false
	}
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i], true
}

// MinPoolJobs is how many passing jobs each side of a comparison needs before the page says one runner is
// slower than another: with fewer, one outlier is the verdict.
const MinPoolJobs = 10

// RunnerStat is one runner's jobs of one project.
type RunnerStat struct {
	Runner, Host string // runner_name (the token when the journal gave no name), and the host whose journal logged it
	Jobs, Failed int
	Passed       int     // jobs that passed: the sample behind P50 and P90
	P50, P90     float64 // seconds, of the jobs that passed
	HasDur       bool
}

// PoolStats is one project's runners of one pool. Pool "" holds the runners that are in no pool: they are listed
// and never compared, because nothing says they accept the same jobs as any other runner.
type PoolStats struct {
	Pool    string
	Runners []RunnerStat
	Slow    string // "slower on ci-1-x (host): p50 55 s is 2.1x the p50 of 26 s on ci-2-x (host)"; only inside a pool

	SlowRunner, SlowHost string // the runner Slow is about
}

// ProjHost is what the evictions of one host did to one project's caches.
type ProjHost struct {
	Host         string
	Evictions    int   // evictions in the window that named this project's cache
	EvictedBytes int64 // their bytes
}

type ProjectRow struct {
	Project      string // full path, or "project <id>" when no job named it
	ProjectID    int64
	Jobs, Failed int
	Pools        []PoolStats // named pools by name, then the runners in no pool
	Hosts        []ProjHost  // hosts that ran it and had evictions of its caches, by host name
}

func projKey(id int64, path string) string {
	if path != "" {
		return path
	}
	return "project " + strconv.FormatInt(id, 10)
}

// runnerLabel names the runner of a job: its name, else its token, else "unknown".
func runnerLabel(j jobs.Job) string {
	switch {
	case j.RunnerName != "":
		return j.RunnerName
	case j.Runner != "":
		return j.Runner
	}
	return "unknown"
}

// poolIndex maps runner name -> pool name from the runner_pools config.
func poolIndex(pools map[string][]string) map[string]string {
	m := map[string]string{}
	for pool, rs := range pools {
		for _, r := range rs {
			m[r] = pool
		}
	}
	return m
}

// Projects is the per project job table over the window ending at now. Job times are only comparable between
// runners that accept the same jobs, so each project's runners are grouped by pool (the runner_pools config)
// and the "slower" note compares only inside a pool. Durations are the jobs that passed (a failed job's time
// says when it broke, not how long the work takes).
func Projects(hs []HostData, now time.Time, window time.Duration, pools map[string][]string) []ProjectRow {
	type rkey struct{ runner, host string }
	type acc struct {
		row    *ProjectRow
		stats  map[rkey]*RunnerStat
		dur    map[rkey][]float64
		hosts  map[string]bool
		poolOf map[rkey]string
	}
	byKey := map[string]*acc{}
	idPath := projectPaths(hs)
	pidx := poolIndex(pools)
	for _, h := range hs {
		for _, j := range h.Jobs {
			if now.Sub(j.Time) > window || j.Time.After(now.Add(time.Hour)) {
				continue
			}
			path := j.Project
			if path == "" {
				path = idPath[j.ProjectID]
			}
			k := projKey(j.ProjectID, path)
			a := byKey[k]
			if a == nil {
				a = &acc{row: &ProjectRow{Project: k, ProjectID: j.ProjectID}, stats: map[rkey]*RunnerStat{}, dur: map[rkey][]float64{}, hosts: map[string]bool{}, poolOf: map[rkey]string{}}
				byKey[k] = a
			}
			rk := rkey{runnerLabel(j), h.Name}
			st := a.stats[rk]
			if st == nil {
				st = &RunnerStat{Runner: rk.runner, Host: h.Name}
				a.stats[rk] = st
				a.poolOf[rk] = pidx[j.RunnerName] // "" for no name or no pool
			}
			a.hosts[h.Name] = true
			a.row.Jobs++
			st.Jobs++
			if j.OK() {
				a.dur[rk] = append(a.dur[rk], j.DurationS)
			} else if j.Failed() {
				a.row.Failed++
				st.Failed++
			}
		}
	}
	evs := map[string][]scan.Eviction{}
	for _, h := range hs {
		if h.Snap != nil {
			evs[h.Name] = h.Snap.Evictions
		}
	}
	var out []ProjectRow
	for _, a := range byKey {
		byPool := map[string]*PoolStats{}
		for rk, st := range a.stats {
			d := a.dur[rk]
			sort.Float64s(d)
			st.Passed = len(d)
			st.P50, st.HasDur = Percentile(d, 50)
			st.P90, _ = Percentile(d, 90)
			pn := a.poolOf[rk]
			ps := byPool[pn]
			if ps == nil {
				ps = &PoolStats{Pool: pn}
				byPool[pn] = ps
			}
			ps.Runners = append(ps.Runners, *st)
		}
		for _, ps := range byPool {
			sort.Slice(ps.Runners, func(i, j int) bool {
				if ps.Runners[i].Host != ps.Runners[j].Host {
					return ps.Runners[i].Host < ps.Runners[j].Host
				}
				return ps.Runners[i].Runner < ps.Runners[j].Runner
			})
			if ps.Pool != "" {
				ps.Slow, ps.SlowRunner, ps.SlowHost = slowNote(ps.Runners)
			}
			a.row.Pools = append(a.row.Pools, *ps)
		}
		sort.Slice(a.row.Pools, func(i, j int) bool { // named pools by name, the runners in no pool last
			pi, pj := a.row.Pools[i].Pool, a.row.Pools[j].Pool
			if (pi == "") != (pj == "") {
				return pj == ""
			}
			return pi < pj
		})
		var names []string
		for h := range a.hosts {
			names = append(names, h)
		}
		sort.Strings(names)
		for _, name := range names {
			n, b := EvictionsFor(evs[name], now, window, a.row.ProjectID, a.row.Project)
			if n > 0 {
				a.row.Hosts = append(a.row.Hosts, ProjHost{Host: name, Evictions: n, EvictedBytes: b})
			}
		}
		out = append(out, *a.row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Jobs != out[j].Jobs {
			return out[i].Jobs > out[j].Jobs
		}
		return out[i].Project < out[j].Project
	})
	return out
}

// slowNote compares the runners of one pool: the slowest p50 against the fastest, when the slowest is at least
// twice as slow and 10 s slower, with MinPoolJobs passing jobs on each side. It is phrased as the ratio of the
// two p50s, not as a cause: a ratio between runners of one pool can come from a cold cache, a slower disk or a
// busier host, and the page cannot tell which.
func slowNote(rs []RunnerStat) (note, runner, host string) {
	var slow, fast *RunnerStat
	for i := range rs {
		r := &rs[i]
		if !r.HasDur || r.Passed < MinPoolJobs {
			continue
		}
		if slow == nil || r.P50 > slow.P50 {
			slow = r
		}
		if fast == nil || r.P50 < fast.P50 {
			fast = r
		}
	}
	if slow == nil || fast == nil || slow == fast || slow.P50 < 2*fast.P50 || slow.P50-fast.P50 < 10 {
		return "", "", ""
	}
	return fmt.Sprintf("slower on %s (%s): p50 %s is %.1fx the p50 %s on %s (%s)", slow.Runner, slow.Host, Secs(slow.P50), slow.P50/math.Max(fast.P50, 0.1), Secs(fast.P50), fast.Runner, fast.Host), slow.Runner, slow.Host
}

// Secs formats a duration in seconds: "8s", "2m 5s", "1h 3m".
func Secs(s float64) string {
	n := int(math.Round(s))
	switch {
	case n < 60:
		return fmt.Sprintf("%ds", n)
	case n < 3600:
		return twoUnits(n/60, "m", n%60, "s")
	}
	return twoUnits(n/3600, "h", n%3600/60, "m")
}

func twoUnits(a int, ua string, b int, ub string) string {
	if b == 0 {
		return fmt.Sprintf("%d%s", a, ua)
	}
	return fmt.Sprintf("%d%s %d%s", a, ua, b, ub)
}

// EvictionsFor counts the evictions in the window that touched one project's own caches: its runner cache
// volume (project id in the name) or a path or item name holding the project's path. Evictions of caches
// every project shares (Go build cache) or of whole runner build directories name no project and are not
// counted here; see SharedEvictions.
func EvictionsFor(evs []scan.Eviction, now time.Time, window time.Duration, projectID int64, project string) (n int, bytes int64) {
	for _, e := range evs {
		if now.Sub(e.Time) > window {
			continue
		}
		hit := false
		if e.ProjectID != "" {
			hit = projectID > 0 && e.ProjectID == strconv.FormatInt(projectID, 10)
		} else if project != "" && !strings.HasPrefix(project, "project ") {
			hit = strings.Contains(e.Path, "/"+project) || strings.Contains(e.Name, project) || e.Owner == project
		}
		if hit {
			n++
			bytes += e.Bytes
		}
	}
	return
}

// SharedEvictions counts the evictions in the window that belong to no single project: they cooled caches
// every project on the host uses.
func SharedEvictions(evs []scan.Eviction, now time.Time, window time.Duration) (n int, bytes int64) {
	for _, e := range evs {
		if now.Sub(e.Time) <= window && e.ProjectID == "" {
			n++
			bytes += e.Bytes
		}
	}
	return
}

// projectPaths maps project id to path from every job any host recorded.
func projectPaths(hs []HostData) map[int64]string {
	m := map[int64]string{}
	for _, h := range hs {
		for _, j := range h.Jobs {
			if j.ProjectID > 0 && j.Project != "" {
				m[j.ProjectID] = j.Project
			}
		}
	}
	return m
}

// ---- runner tokens ----

type RunnerRow struct {
	Runner, Name, Host string
	Jobs               int
	Last               time.Time
}

// Runners lists each runner token seen in the window with the host whose journal logged it.
func Runners(hs []HostData, now time.Time, window time.Duration) []RunnerRow {
	type key struct{ runner, host string }
	rows := map[key]*RunnerRow{}
	for _, h := range hs {
		for _, j := range h.Jobs {
			if j.Runner == "" || now.Sub(j.Time) > window {
				continue
			}
			k := key{j.Runner, h.Name}
			r := rows[k]
			if r == nil {
				r = &RunnerRow{Runner: j.Runner, Host: h.Name}
				rows[k] = r
			}
			r.Jobs++
			if j.RunnerName != "" {
				r.Name = j.RunnerName
			}
			if j.Time.After(r.Last) {
				r.Last = j.Time
			}
		}
	}
	var out []RunnerRow
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		if out[i].Jobs != out[j].Jobs {
			return out[i].Jobs > out[j].Jobs
		}
		return out[i].Runner < out[j].Runner
	})
	return out
}
