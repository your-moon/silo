package ci

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func dir(identity, sub string, size int64, used time.Time) scan.Item {
	return scan.Item{Kind: scan.KindDir, Sub: sub, Identity: identity, Name: identity, Size: size, LastUsed: used}
}

func host(name string, items ...scan.Item) HostData {
	return HostData{Name: name, Snap: &scan.Snapshot{Host: name, Time: now, Items: items}}
}

func TestDuplicatesGroupsByIdentityAndKind(t *testing.T) {
	gb := int64(1) << 30
	ci1 := host("ci-1", dir("go-build/build", "job-cache", 28*gb, now.Add(-time.Hour)), dir("node-cache", "job-cache", 5*gb, now), dir("only-here", "job-cache", gb, now))
	ci2 := host("ci-2", dir("go-build/build", "job-cache", 15*gb, now.Add(-3*time.Hour)), dir("node-cache", "proxy", 2*gb, now))
	got := Duplicates([]HostData{ci1, ci2})
	if len(got) != 1 {
		t.Fatalf("want only the go build cache (node-cache differs in kind, only-here is on one host): %+v", got)
	}
	g := got[0]
	if g.Identity != "go-build/build" || g.Total != 43*gb || len(g.Hosts) != 2 || g.Hosts[0].Host != "ci-1" || g.Hosts[1].Bytes != 15*gb {
		t.Fatalf("%+v", g)
	}
	if !g.Hosts[1].LastUsed.Equal(now.Add(-3 * time.Hour)) {
		t.Errorf("last use %v", g.Hosts[1].LastUsed)
	}
}

// ci-2 mounts ci-1's Go cache over virtiofs: the same bytes must not be counted on both hosts.
func TestDuplicatesDoNotCountASharedMountTwice(t *testing.T) {
	gb := int64(1) << 30
	shared := dir("go-build/build", "job-cache", 28*gb, now)
	shared.Remote = "virtiofs"
	got := Duplicates([]HostData{host("ci-1", dir("go-build/build", "job-cache", 28*gb, now)), host("ci-2", shared)})
	if len(got) != 1 || got[0].Total != 28*gb || len(got[0].Hosts) != 1 || len(got[0].Shared) != 1 || got[0].Shared[0] != "ci-2" {
		t.Fatalf("%+v", got)
	}
	// A shared copy alone is not a duplicate.
	if got := Duplicates([]HostData{host("ci-2", shared)}); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// Several copies on one host add up to one entry for that host.
	two := host("a", dir("x", "job-cache", 5, now), dir("x", "job-cache", 7, now.Add(-time.Hour)))
	g := Duplicates([]HostData{two, host("b", dir("x", "job-cache", 1, now))})
	if len(g) != 1 || len(g[0].Hosts) != 2 || g[0].Hosts[0].Bytes != 12 {
		t.Fatalf("%+v", g)
	}
}

func TestPercentile(t *testing.T) {
	s := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for _, c := range []struct {
		p, want float64
	}{{50, 5}, {90, 9}, {100, 10}, {1, 1}} {
		if v, ok := Percentile(s, c.p); !ok || v != c.want {
			t.Errorf("p%v = %v want %v", c.p, v, c.want)
		}
	}
	if _, ok := Percentile(nil, 50); ok {
		t.Error("no values")
	}
}

func jb(id int64, project string, pid int64, host string, dur float64, ok bool, ago time.Duration) jobs.Job {
	st := "success"
	if !ok {
		st = "failed"
	}
	return jobs.Job{ID: id, Project: project, ProjectID: pid, Status: st, DurationS: dur, Runner: "r-" + host, Time: now.Add(-ago)}
}

// jr is a job by a named runner with its token.
func jr(id int64, project string, pid int64, runner, token string, dur float64, ok bool, ago time.Duration) jobs.Job {
	j := jb(id, project, pid, "", dur, ok, ago)
	j.Runner, j.RunnerName = token, runner
	return j
}

// nJobs is n passing jobs of one project by one runner on one host, all lasting dur seconds.
func nJobs(first int64, n int, project string, pid int64, runner, token string, dur float64) []jobs.Job {
	var out []jobs.Job
	for i := 0; i < n; i++ {
		out = append(out, jr(first+int64(i), project, pid, runner, token, dur, true, time.Hour))
	}
	return out
}

var poolsCfg = map[string][]string{"shared": {"ci-1-shared", "ci-2"}}

func poolOf(r ProjectRow, name string) *PoolStats {
	for i := range r.Pools {
		if r.Pools[i].Pool == name {
			return &r.Pools[i]
		}
	}
	return nil
}

func TestProjectsPerRunnerPercentilesFailuresAndSlowNoteInsideAPool(t *testing.T) {
	const proj = "acme/android-app"
	var sb, t1 []jobs.Job
	for i, d := range []float64{100, 115, 120, 130, 100, 115, 120, 130, 110, 125} { // ten passing jobs on ci-1
		sb = append(sb, jr(int64(i+1), proj, 7, "ci-1-shared", "tokA", d, true, time.Hour))
	}
	sb = append(sb, jr(50, proj, 7, "ci-1-shared", "tokA", 500, false, time.Hour)) // a slow failure: not in the percentiles
	for i := 0; i < 10; i++ {
		t1 = append(t1, jr(int64(100+i), proj, 7, "ci-2", "tokB", []float64{8, 9, 8, 10, 8, 9, 8, 10, 8, 9}[i], true, 2*time.Hour))
	}
	t1 = append(t1, jr(200, "old/project", 9, "ci-2", "tokB", 50, true, 8*24*time.Hour)) // outside 7 d
	hs := []HostData{{Name: "ci-1", Jobs: sb}, {Name: "ci-2", Jobs: t1}}
	rows := Projects(hs, now, Window, poolsCfg)
	if len(rows) != 1 {
		t.Fatalf("%+v", rows)
	}
	r := rows[0]
	p := poolOf(r, "shared")
	if r.Jobs != 21 || r.Failed != 1 || p == nil || len(r.Pools) != 1 || len(p.Runners) != 2 {
		t.Fatalf("%+v", r)
	}
	if a := p.Runners[0]; a.Runner != "ci-1-shared" || a.Host != "ci-1" || a.Jobs != 11 || a.Failed != 1 || a.Passed != 10 || a.P50 != 115 || a.P90 != 130 {
		t.Fatalf("ci-1 %+v", a)
	}
	if b := p.Runners[1]; b.P50 != 8 || b.P90 != 10 {
		t.Fatalf("ci-2 %+v", b)
	}
	if !strings.Contains(p.Slow, "slower on ci-1-shared (ci-1)") || !strings.Contains(p.Slow, "1 min 55 s") || !strings.Contains(p.Slow, "14.4x") || !strings.Contains(p.Slow, "8 s on ci-2 (ci-2)") {
		t.Errorf("slow note %q", p.Slow)
	}
}

// The mix of jobs differs between runners, so a runner that is in no pool is listed and never compared:
// ci-1-docker runs 6-9 minute DB tests of the same project next to 5 s checks on a shell runner.
func TestProjectsNeverCompareRunnersOutsideAPool(t *testing.T) {
	const proj = "acme/billing"
	var sb, t1 []jobs.Job
	sb = append(sb, nJobs(1, 30, proj, 3, "docker-db", "tokD", 400)...)
	sb = append(sb, nJobs(100, 30, proj, 3, "ci-1-shared", "tokA", 5)...)
	t1 = append(t1, nJobs(200, 30, proj, 3, "ci-2", "tokB", 5)...)
	hs := []HostData{{Name: "ci-1", Jobs: sb}, {Name: "ci-2", Jobs: t1}}
	r := Projects(hs, now, Window, poolsCfg)[0]
	if len(r.Pools) != 2 || r.Pools[0].Pool != "shared" || r.Pools[1].Pool != "" {
		t.Fatalf("named pools first, then the runners in no pool: %+v", r.Pools)
	}
	if r.Pools[0].Slow != "" {
		t.Errorf("equal p50 inside the pool: %q", r.Pools[0].Slow)
	}
	if r.Pools[1].Slow != "" || len(r.Pools[1].Runners) != 1 || r.Pools[1].Runners[0].Runner != "docker-db" || r.Pools[1].Runners[0].P50 != 400 {
		t.Errorf("no-pool runner: %+v", r.Pools[1])
	}
	// Without the pool config nothing is compared at all.
	r = Projects(hs, now, Window, nil)[0]
	if len(r.Pools) != 1 || r.Pools[0].Pool != "" || r.Pools[0].Slow != "" || len(r.Pools[0].Runners) != 3 {
		t.Errorf("no pools configured: %+v", r.Pools)
	}
	// Two runners of different pools are not compared with each other either.
	two := map[string][]string{"a": {"ci-1-shared"}, "b": {"ci-2"}}
	slowT1 := append(nJobs(1, 30, proj, 3, "ci-1-shared", "tokA", 5), nJobs(100, 30, proj, 3, "ci-2", "tokB", 100)...)
	r = Projects([]HostData{{Name: "x", Jobs: slowT1}}, now, Window, two)[0]
	for _, p := range r.Pools {
		if p.Slow != "" {
			t.Errorf("pool %s compared across pools: %q", p.Pool, p.Slow)
		}
	}
}

// The verdict needs MinPoolJobs passing jobs on each side, and a failed job does not count towards them.
func TestProjectsSlowNoteNeedsTenPassingJobsOnEachSide(t *testing.T) {
	for _, c := range []struct {
		slowN, fastN int
		want         bool
	}{{10, 10, true}, {9, 10, false}, {10, 9, false}, {40, 1, false}} {
		var sb, t1 []jobs.Job
		sb = nJobs(1, c.slowN, "p/x", 1, "ci-1-shared", "tokA", 100)
		t1 = nJobs(500, c.fastN, "p/x", 1, "ci-2", "tokB", 5)
		r := Projects([]HostData{{Name: "a", Jobs: sb}, {Name: "b", Jobs: t1}}, now, Window, poolsCfg)[0]
		if got := poolOf(r, "shared").Slow != ""; got != c.want {
			t.Errorf("%d passing vs %d: note %v want %v (%q)", c.slowN, c.fastN, got, c.want, poolOf(r, "shared").Slow)
		}
	}
	// Ten jobs on the slow side of which three failed: seven passing, no verdict.
	sb := append(nJobs(1, 7, "p/x", 1, "ci-1-shared", "tokA", 100), jr(90, "p/x", 1, "ci-1-shared", "tokA", 100, false, time.Hour), jr(91, "p/x", 1, "ci-1-shared", "tokA", 100, false, time.Hour), jr(92, "p/x", 1, "ci-1-shared", "tokA", 100, false, time.Hour))
	r := Projects([]HostData{{Name: "a", Jobs: sb}, {Name: "b", Jobs: nJobs(500, 12, "p/x", 1, "ci-2", "tokB", 5)}}, now, Window, poolsCfg)[0]
	if s := poolOf(r, "shared").Slow; s != "" {
		t.Errorf("failed jobs counted as sample: %q", s)
	}
	// Under twice as slow, or under 10 s slower: no note.
	for _, c := range []struct{ slow, fast float64 }{{19, 10}, {30, 20}, {14, 8}} { // 1.9x; 1.5x and 10 s apart; 1.75x and 6 s apart
		r = Projects([]HostData{{Name: "a", Jobs: nJobs(1, 10, "p/x", 1, "ci-1-shared", "tokA", c.slow)}, {Name: "b", Jobs: nJobs(500, 10, "p/x", 1, "ci-2", "tokB", c.fast)}}, now, Window, poolsCfg)[0]
		if s := poolOf(r, "shared").Slow; s != "" {
			t.Errorf("%v against %v is not a verdict: %q", c.slow, c.fast, s)
		}
	}
}

func TestProjectsJoinEvictionsToTheProjectsCaches(t *testing.T) {
	sb := HostData{Name: "ci-1", Jobs: []jobs.Job{jb(1, "acme/lint-bot", 201, "ci-1", 7, true, time.Hour)},
		Snap: &scan.Snapshot{Evictions: []scan.Eviction{
			{Time: now.Add(-time.Hour), Bytes: 100, ProjectID: "201", Name: "runner-x-project-201-concurrent-0-cache-ab"},
			{Time: now.Add(-2 * time.Hour), Bytes: 50, Path: "/home/gitlab-runner/builds/tok/0/acme/lint-bot", Name: "x"},
			{Time: now.Add(-time.Hour), Bytes: 999, ProjectID: "7"},          // another project
			{Time: now.Add(-time.Hour), Bytes: 1000, Name: "go-build/build"}, // a cache every project uses
			{Time: now.Add(-9 * 24 * time.Hour), Bytes: 5, ProjectID: "201"}, // outside the window
		}}}
	r := Projects([]HostData{sb}, now, Window, nil)[0]
	if len(r.Hosts) != 1 || r.Hosts[0].Evictions != 2 || r.Hosts[0].EvictedBytes != 150 {
		t.Fatalf("%+v", r.Hosts[0])
	}
	// Host-wide: the evictions that name no project (the path one and the Go build cache), inside the window.
	if n, b := SharedEvictions(sb.Snap.Evictions, now, Window); n != 2 || b != 1050 {
		t.Fatalf("shared %d %d", n, b)
	}
}

func TestRunnersMapTokenToHost(t *testing.T) {
	hs := []HostData{{Name: "ci-1", Jobs: []jobs.Job{jb(1, "a/b", 1, "ci-1", 1, true, time.Hour), jb(2, "a/b", 1, "ci-1", 1, true, time.Hour)}},
		{Name: "ci-2", Jobs: []jobs.Job{jb(3, "a/b", 1, "ci-2", 1, true, time.Hour)}}}
	got := Runners(hs, now, Window)
	if len(got) != 2 || got[0].Runner != "r-ci-1" || got[0].Host != "ci-1" || got[0].Jobs != 2 || got[1].Host != "ci-2" {
		t.Fatalf("%+v", got)
	}
}

// buildsItem is one runner's builds directory: /home/gitlab-runner/builds/<token>, with its git checkouts.
func buildsItem(token string, cos ...scan.Checkout) scan.Item {
	return scan.Item{Kind: scan.KindDir, Name: "runner-builds/" + token, Path: "/home/gitlab-runner/builds/" + token, Identity: "runner-builds/" + token, Checkouts: cos}
}

func volumeItem(pid string, size int64, used time.Time) scan.Item {
	return scan.Item{Kind: scan.KindVolume, Name: "runner-" + pid + "-cache-ab", Labels: "project.id=" + pid, Size: size, LastUsed: used}
}

func warmRow(t *testing.T, rows []WarmRow, project string) WarmRow {
	t.Helper()
	for _, r := range rows {
		if r.Project == project {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", project, rows)
	return WarmRow{}
}

func coldKinds(r WarmRow) string {
	var out []string
	for _, c := range r.Cold {
		out = append(out, c.Host+":"+c.Kind)
	}
	return strings.Join(out, ",")
}

const gb = int64(1) << 30

// A checkout is matched to its project by the path below the slot, however deep the namespace is, and shows its
// size and newest use per host.
func TestWarmthMatchesCheckoutsToProjectsByPathBelowTheSlot(t *testing.T) {
	sb := host("ci-1", buildsItem("tokA",
		scan.Checkout{Path: "0/acme/api", Size: 3 * gb, LastUsed: now.Add(-time.Hour)},
		scan.Checkout{Path: "2/acme/api", Size: gb, LastUsed: now.Add(-5 * time.Hour)}, // a second slot adds up
		scan.Checkout{Path: "1/acme/platform/services/protos", Size: 7, LastUsed: now}, // nested namespaces
		scan.Checkout{Path: "0/acme/lint-bot", Size: 5}))
	sb.Jobs = []jobs.Job{jr(1, "acme/api", 101, "ci-1-shared", "tokA", 60, true, time.Hour)}
	rows := Warmth([]HostData{sb, host("ci-2")}, now, Window, poolsCfg)
	be := warmRow(t, rows, "acme/api")
	if c := be.Cells[0]; c.Checkout != 4*gb || !c.LastUsed.Equal(now.Add(-time.Hour)) || c.Jobs != 1 || !c.Warm() {
		t.Fatalf("ci-1 cell %+v", c)
	}
	if be.Cells[1].Warm() {
		t.Errorf("ci-2 has nothing: %+v", be.Cells[1])
	}
	if c := warmRow(t, rows, "acme/platform/services/protos").Cells[0]; c.Checkout != 7 {
		t.Errorf("nested namespace: %+v", c)
	}
	for _, r := range rows { // no row keeps the slot number
		if strings.HasPrefix(r.Project, "0/") || strings.HasPrefix(r.Project, "1/") || strings.HasPrefix(r.Project, "2/") {
			t.Errorf("slot kept in %q", r.Project)
		}
	}
	// A cache volume joins the checkout under one row through the job's id -> path.
	sb.Snap.Items = append(sb.Snap.Items, volumeItem("101", gb, now.Add(-2*time.Hour)))
	be = warmRow(t, Warmth([]HostData{sb, host("ci-2")}, now, Window, poolsCfg), "acme/api")
	if be.Cells[0].Cache != gb || be.Cells[0].Checkout != 4*gb {
		t.Errorf("volume not joined: %+v", be.Cells[0])
	}
}

func TestCheckoutProjectDropsTheSlotNumber(t *testing.T) {
	known := map[string]bool{"2024/x": true}
	for in, want := range map[string]string{
		"0/acme/lint-bot": "acme/lint-bot", "12/a/b/c": "a/b/c", "internal/x": "internal/x",
		"0/2024/x": "2024/x", "2024/x": "2024/x", // a project whose group is a number keeps it
	} {
		if got := checkoutProject(in, known); got != want {
			t.Errorf("%q -> %q want %q", in, got, want)
		}
	}
}

// Cold is a statement about one kind of cache: a shell runner keeps checkouts, a docker runner keeps cache
// volumes, and the comparison is with a runner of the same pool.
func TestWarmthColdNeedsARunnerThatKeepsThatKindAndAPeerInItsPool(t *testing.T) {
	const proj = "acme/api"
	sbShell := jr(1, proj, 101, "ci-1-shared", "tokA", 60, true, time.Hour) // tokA has a builds dir on ci-1: a shell runner
	t1Shell := jr(2, proj, 101, "ci-2", "tokB", 60, true, time.Hour)
	mk := func(sbItems, t1Items []scan.Item, sbJobs, t1Jobs []jobs.Job) []HostData {
		sb, t1 := host("ci-1", sbItems...), host("ci-2", t1Items...)
		sb.Jobs, t1.Jobs = sbJobs, t1Jobs
		return []HostData{sb, t1}
	}
	checkout := scan.Checkout{Path: "0/" + proj, Size: gb, LastUsed: now}

	// Shell runners of one pool, a checkout on ci-1 only: cold on ci-2 (checkout).
	hs := mk([]scan.Item{buildsItem("tokA", checkout)}, []scan.Item{buildsItem("tokB")}, []jobs.Job{sbShell}, []jobs.Job{t1Shell})
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, poolsCfg), proj)); got != "ci-2:checkout" {
		t.Errorf("shell runners, one checkout: %q", got)
	}
	// Same data, pool membership removed: nothing says the runners take the same jobs.
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, nil), proj)); got != "" {
		t.Errorf("no pool: %q", got)
	}
	other := map[string][]string{"a": {"ci-1-shared"}, "b": {"ci-2"}}
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, other), proj)); got != "" {
		t.Errorf("runners in different pools: %q", got)
	}
	// Warm on both: not flagged.
	hs = mk([]scan.Item{buildsItem("tokA", checkout)}, []scan.Item{buildsItem("tokB", scan.Checkout{Path: "3/" + proj, Size: 1})}, []jobs.Job{sbShell}, []jobs.Job{t1Shell})
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, poolsCfg), proj)); got != "" {
		t.Errorf("both warm: %q", got)
	}
	// Nothing kept anywhere, or the project ran on one host only: never cold.
	hs = mk([]scan.Item{buildsItem("tokA")}, []scan.Item{buildsItem("tokB")}, []jobs.Job{sbShell}, []jobs.Job{t1Shell})
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, poolsCfg), proj)); got != "" {
		t.Errorf("nothing kept anywhere: %q", got)
	}
	hs = mk([]scan.Item{buildsItem("tokA", checkout)}, []scan.Item{buildsItem("tokB")}, []jobs.Job{sbShell}, nil)
	if got := coldKinds(warmRow(t, Warmth(hs, now, Window, poolsCfg), proj)); got != "" {
		t.Errorf("one host: %q", got)
	}
}

// A docker cache volume exists only where a docker-executor runner ran the project. ci-2 has a shell runner
// only, so "cold on ci-2" for a volume kept on ci-1 would be a statement about a cache it cannot have.
func TestWarmthDockerVolumeColdOnlyBetweenDockerRunnersOfOnePool(t *testing.T) {
	const proj = "acme/billing"
	// ci-1: a docker runner (no builds dir for its token) with the project's volume; ci-2: a shell runner.
	sb := host("ci-1", volumeItem("3", 9*gb, now), buildsItem("tokA"))
	sb.Jobs = []jobs.Job{jr(1, proj, 3, "sb-docker", "tokD", 300, true, time.Hour)}
	t1 := host("ci-2", buildsItem("tokB"))
	t1.Jobs = []jobs.Job{jr(2, proj, 3, "ci-2", "tokB", 5, true, time.Hour)}
	for name, pools := range map[string]map[string][]string{
		"no pool":     nil,
		"shared pool": {"p": {"sb-docker", "ci-2"}}, // even in one pool: the shell runner cannot keep a volume
	} {
		if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1}, now, Window, pools), proj)); got != "" {
			t.Errorf("%s: cold flagged on a shell-only host: %q", name, got)
		}
	}
	// Two docker runners of one pool, the volume on ci-1 only: cold on ci-2 (docker cache).
	t1d := host("ci-2", volumeItem("77", 1, now), buildsItem("tokB")) // ci-2 has docker runners, for another project
	t1d.Jobs = []jobs.Job{jr(2, proj, 3, "t1-docker", "tokE", 5, true, time.Hour)}
	pools := map[string][]string{"docker": {"sb-docker", "t1-docker"}}
	if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1d}, now, Window, pools), proj)); got != "ci-2:docker cache" {
		t.Errorf("two docker runners: %q", got)
	}
	// A shell runner on a host that also has volumes (for another project) still cannot keep this project's.
	t1s := host("ci-2", volumeItem("77", 1, now), buildsItem("tokB"))
	t1s.Jobs = t1.Jobs
	if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1s}, now, Window, map[string][]string{"p": {"sb-docker", "ci-2"}}), proj)); got != "" {
		t.Errorf("shell runner, host with volumes: %q", got)
	}
	// ... and not when ci-2 has no volumes at all (no evidence its runner is a docker one).
	t1x := host("ci-2", buildsItem("tokB"))
	t1x.Jobs = t1d.Jobs
	if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1x}, now, Window, pools), proj)); got != "" {
		t.Errorf("no volume on ci-2: %q", got)
	}
	// ... and not when the runners are in different pools.
	diff := map[string][]string{"a": {"sb-docker"}, "b": {"t1-docker"}}
	if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1d}, now, Window, diff), proj)); got != "" {
		t.Errorf("different pools: %q", got)
	}
}

// A checkouts directory on a shared mount (virtiofs) is the owner's disk seen from another host: it counts as
// kept on every host that mounts it, so that host is not cold.
func TestWarmthSharedMountCountsAsWarmOnEveryMountingHost(t *testing.T) {
	const proj = "acme/api"
	co := scan.Checkout{Path: "0/" + proj, Size: 2 * gb, LastUsed: now}
	sb := host("ci-1", buildsItem("tokA", co))
	sb.Jobs = []jobs.Job{jr(1, proj, 101, "ci-1-shared", "tokA", 60, true, time.Hour)}
	mount := buildsItem("tokB")
	mount.Identity, mount.Remote = "runner-builds/tokA", "virtiofs"
	sb.Snap.Items[0].Identity = "runner-builds/tokA"
	t1 := host("ci-2", mount, buildsItem("tokB"))
	t1.Snap.Items = t1.Snap.Items[:1]
	t1.Jobs = []jobs.Job{jr(2, proj, 101, "ci-2", "tokB", 60, true, time.Hour)}
	r := warmRow(t, Warmth([]HostData{sb, t1}, now, Window, poolsCfg), proj)
	if r.Cells[1].Checkout != 2*gb || len(r.Cold) != 0 {
		t.Errorf("mounting host: %+v cold %v", r.Cells[1], r.Cold)
	}
	// Without the mount ci-2 is cold.
	t1.Snap.Items = []scan.Item{buildsItem("tokB")}
	if got := coldKinds(warmRow(t, Warmth([]HostData{sb, t1}, now, Window, poolsCfg), proj)); got != "ci-2:checkout" {
		t.Errorf("no mount: %q", got)
	}
}

// A builds directory whose size was carried over from a walk that predates the checkout list has no list: "no
// checkout" there is not a fact, so the host is not called cold until the next walk lists it.
func TestWarmthNoColdVerdictFromAnUnlistedBuildsDirectory(t *testing.T) {
	const proj = "acme/api"
	co := scan.Checkout{Path: "0/" + proj, Size: gb, LastUsed: now}
	mk := func(t1Builds scan.Item) []HostData {
		sb := host("ci-1", buildsItem("tokA", co))
		sb.Jobs = []jobs.Job{jr(1, proj, 101, "ci-1-shared", "tokA", 60, true, time.Hour)}
		t1 := host("ci-2", t1Builds)
		t1.Jobs = []jobs.Job{jr(2, proj, 101, "ci-2", "tokB", 60, true, time.Hour)}
		return []HostData{sb, t1}
	}
	unlisted := buildsItem("tokB")
	unlisted.Size, unlisted.Reused = 400<<20, true
	r := warmRow(t, Warmth(mk(unlisted), now, Window, poolsCfg), proj)
	if len(r.Cold) != 0 || !r.Cells[1].CheckoutUnknown || r.Cells[0].CheckoutUnknown {
		t.Errorf("unlisted: cold %v cells %+v", r.Cold, r.Cells)
	}
	listedEmpty := unlisted // measured now (not carried over) and holds no checkout: that is a fact
	listedEmpty.Reused = false
	if got := coldKinds(warmRow(t, Warmth(mk(listedEmpty), now, Window, poolsCfg), proj)); got != "ci-2:checkout" {
		t.Errorf("measured and empty: %q", got)
	}
	tiny := unlisted
	tiny.Size = 4096 // a carried-over empty directory
	if got := coldKinds(warmRow(t, Warmth(mk(tiny), now, Window, poolsCfg), proj)); got != "ci-2:checkout" {
		t.Errorf("carried-over empty directory: %q", got)
	}
}
