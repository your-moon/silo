package ci

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

// WarmCell is one project on one host: what is kept there and how much it ran there.
type WarmCell struct {
	Host     string
	Checkout int64     // bytes of the project's git checkouts on the runner
	Cache    int64     // bytes of its runner cache volumes
	LastUsed time.Time // newest use of either
	Jobs     int       // jobs it ran on this host in the window
	// CheckoutUnknown: the host's builds directories were last measured before checkouts were listed (the size is
	// carried over from that walk), so "no checkout" says nothing until the next walk.
	CheckoutUnknown bool
}

// Warm is true when something of the project is kept on the host.
func (c WarmCell) Warm() bool { return c.Checkout+c.Cache > 0 }

// ColdHost is a host that ran a project, kept none of one kind of cache for it, while another host running
// the same pool did. Kind is "checkout" or "docker cache".
type ColdHost struct{ Host, Kind string }

type WarmRow struct {
	Project   string
	ProjectID int64
	Cells     []WarmCell // one per host, in the order the hosts were given
	Cold      []ColdHost
}

// unlistedMin is how big a carried-over builds directory with no checkout list must be to count as "not
// listed yet" rather than empty.
const unlistedMin = 1 << 20

const (
	kindCheckout = "checkout"
	kindVolume   = "docker cache"
)

// checkoutProject turns a checkout path relative to a runner builds directory (<slot>/<group>/.../<project>)
// into the project path: the slot number is dropped. known holds the project paths the jobs named: a path that
// is a known project as it stands (a group whose name is all digits) keeps its first segment.
func checkoutProject(rel string, known map[string]bool) string {
	if known[rel] {
		return rel
	}
	first, rest, ok := strings.Cut(rel, "/")
	if ok && first != "" && strings.Trim(first, "0123456789") == "" {
		return rest
	}
	return rel
}

// run is one runner that ran a project on a host in the window.
type run struct {
	pool  string // "" when the runner is in no pool
	shell bool   // its token directory is under the host's runner builds: it keeps checkouts there
	label string
}

// keeps says whether a runner of this kind would leave this kind of cache on its host. A shell runner leaves
// its checkout in the builds directory and no docker volume; a docker runner is the other way round, and only
// a host that has runner cache volumes at all can have one.
func (r run) keeps(kind string, hostHasVolumes bool) bool {
	if kind == kindCheckout {
		return r.shell
	}
	return !r.shell && hostHasVolumes
}

// Warmth is the project x host table: from each host's runner checkouts (directory items that list
// checkouts) and runner cache volumes (volume items that name a project id). A project's jobs name its path
// and id, which joins the two. A checkout directory on a shared mount (virtiofs) is warm on every host that
// mounts it. A project is Cold on a host only when that host ran it through a runner that would keep that kind
// of cache (shell: checkout, docker: cache volume), kept none, and another host running a runner of the same
// pool kept some: a host whose only runner is a shell runner can never have a docker cache volume, and a
// pool-less runner has nothing to be compared with.
func Warmth(hs []HostData, now time.Time, window time.Duration, pools map[string][]string) []WarmRow {
	idPath := projectPaths(hs)
	known := map[string]bool{}
	for _, p := range idPath {
		known[p] = true
	}
	for _, h := range hs {
		for _, j := range h.Jobs {
			if j.Project != "" {
				known[j.Project] = true
			}
		}
	}
	pidx := poolIndex(pools)
	rows := map[string]*WarmRow{}
	cells := map[string]map[string]*WarmCell{}
	runs := map[string]map[string][]run{} // project -> host -> runners that ran it
	cell := func(project string, id int64, host string) *WarmCell {
		r := rows[project]
		if r == nil {
			r = &WarmRow{Project: project, ProjectID: id}
			rows[project], cells[project], runs[project] = r, map[string]*WarmCell{}, map[string][]run{}
		}
		if r.ProjectID == 0 {
			r.ProjectID = id
		}
		c := cells[project][host]
		if c == nil {
			c = &WarmCell{Host: host}
			cells[project][host] = c
		}
		return c
	}
	// Checkouts of directories on the owning host, by cache identity: what a mounting host sees.
	owned := map[string][]scan.Checkout{}
	for _, h := range hs {
		if h.Snap == nil {
			continue
		}
		for _, it := range h.Snap.Items {
			if it.Kind == scan.KindDir && it.Remote == "" && it.Identity != "" && len(it.Checkouts) > 0 {
				owned[it.Identity] = append(owned[it.Identity], it.Checkouts...)
			}
		}
	}
	tokens := map[string]map[string]bool{} // host -> runner token directories under builds/
	hasVolumes := map[string]bool{}
	unlisted := map[string]bool{}
	for _, h := range hs {
		tokens[h.Name] = map[string]bool{}
		if h.Snap == nil {
			continue
		}
		for _, it := range h.Snap.Items {
			switch {
			case it.Kind == scan.KindDir && filepath.Base(filepath.Dir(it.Path)) == "builds":
				tokens[h.Name][filepath.Base(it.Path)] = true
				if it.Remote == "" && it.Reused && len(it.Checkouts) == 0 && it.Size > unlistedMin {
					unlisted[h.Name] = true
				}
			case it.Kind == scan.KindVolume && scan.ProjectID(it) != "":
				hasVolumes[h.Name] = true
			}
		}
		for _, it := range h.Snap.Items {
			switch {
			case it.Kind == scan.KindDir:
				cos := it.Checkouts
				if it.Remote != "" && len(cos) == 0 {
					cos = owned[it.Identity]
				}
				for _, co := range cos {
					c := cell(checkoutProject(co.Path, known), 0, h.Name)
					c.Checkout += co.Size
					if co.LastUsed.After(c.LastUsed) {
						c.LastUsed = co.LastUsed
					}
				}
			case it.Kind == scan.KindVolume:
				idStr := scan.ProjectID(it)
				if idStr == "" {
					continue
				}
				id := atoi(idStr)
				c := cell(projKey(id, idPath[id]), id, h.Name)
				c.Cache += it.Size
				if it.LastUsed.After(c.LastUsed) {
					c.LastUsed = it.LastUsed
				}
			}
		}
	}
	for _, h := range hs {
		seen := map[string]map[string]bool{}
		for _, j := range h.Jobs {
			if now.Sub(j.Time) > window {
				continue
			}
			path := j.Project
			if path == "" {
				path = idPath[j.ProjectID]
			}
			k := projKey(j.ProjectID, path)
			cell(k, j.ProjectID, h.Name).Jobs++
			l := runnerLabel(j)
			if seen[k] == nil {
				seen[k] = map[string]bool{}
			}
			if !seen[k][l] {
				seen[k][l] = true
				runs[k][h.Name] = append(runs[k][h.Name], run{pool: pidx[j.RunnerName], shell: tokens[h.Name][j.Runner], label: l})
			}
		}
	}
	var out []WarmRow
	for k, r := range rows {
		for _, h := range hs {
			c := WarmCell{Host: h.Name}
			if have := cells[k][h.Name]; have != nil {
				c = *have
			}
			c.CheckoutUnknown = unlisted[h.Name]
			r.Cells = append(r.Cells, c)
		}
		r.Cold = coldHosts(r.Cells, runs[k], hasVolumes)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if (len(out[i].Cold) > 0) != (len(out[j].Cold) > 0) {
			return len(out[i].Cold) > 0
		}
		if ji, jj := totalJobs(out[i]), totalJobs(out[j]); ji != jj {
			return ji > jj
		}
		return out[i].Project < out[j].Project
	})
	return out
}

func totalJobs(r WarmRow) (n int) {
	for _, c := range r.Cells {
		n += c.Jobs
	}
	return
}

// coldHosts: per kind of cache, the hosts that ran the project through a runner of a pool and kept none of that
// kind, while another host that ran the same pool kept some. Both runners must keep that kind of cache.
func coldHosts(cells []WarmCell, runs map[string][]run, hasVolumes map[string]bool) []ColdHost {
	bytesOf := func(c WarmCell, kind string) int64 {
		if kind == kindCheckout {
			return c.Checkout
		}
		return c.Cache
	}
	var cold []ColdHost
	for _, kind := range []string{kindCheckout, kindVolume} {
		for _, c := range cells {
			if c.Jobs == 0 || bytesOf(c, kind) > 0 || (kind == kindCheckout && c.CheckoutUnknown) {
				continue
			}
			if coldAgainstPeer(c.Host, kind, cells, runs, hasVolumes, bytesOf) {
				cold = append(cold, ColdHost{Host: c.Host, Kind: kind})
			}
		}
	}
	return cold
}

func coldAgainstPeer(host, kind string, cells []WarmCell, runs map[string][]run, hasVolumes map[string]bool, bytesOf func(WarmCell, string) int64) bool {
	for _, mine := range runs[host] {
		if mine.pool == "" || !mine.keeps(kind, hasVolumes[host]) {
			continue
		}
		for _, peer := range cells {
			if peer.Host == host || bytesOf(peer, kind) == 0 {
				continue
			}
			for _, theirs := range runs[peer.Host] {
				if theirs.pool == mine.pool && theirs.keeps(kind, hasVolumes[peer.Host]) {
					return true
				}
			}
		}
	}
	return false
}

func atoi(s string) int64 {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int64(c-'0')
	}
	return n
}
