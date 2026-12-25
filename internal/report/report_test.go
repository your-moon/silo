package report

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func sample(size int64) *scan.Snapshot {
	return &scan.Snapshot{
		Time: now, Host: "ci-2",
		Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 100e9, Used: 91e9, Free: 9e9}},
		Items: []scan.Item{
			{ID: "dir:/var/lib/team-b-ci/a", Name: "team-b-ci/a", Kind: scan.KindDir, Sub: "job-cache", Owner: "team-b", Size: size, Mount: "/", Path: "/var/lib/team-b-ci/a", LastUsed: now.Add(-72 * time.Hour)},
			{ID: "volume:v1", Name: "runner-x-cache-y", Kind: scan.KindVolume, Owner: "project-1", Size: 1500e6, Mount: "/", Dangling: true, Ref: "runner-x-cache-y", LastUsed: now.Add(-100 * time.Hour)},
			{ID: "dir:/x", Name: "mystery<script>", Kind: scan.KindDir, Owner: scan.OwnerUnknown, Size: 1e9, Mount: "/", Path: "/x"},
		},
	}
}

func TestHTMLSelfContainedEscapedAndGrowth(t *testing.T) {
	prev := sample(5e9)
	prev.Time = now.Add(-9 * 24 * time.Hour)
	cur := sample(20e9)
	v := NewView(cur, []*scan.Snapshot{prev})
	p := plan.Build(cur, plan.Options{TargetPct: 80, ProtectRecent: 2 * time.Hour, Now: now})
	var b bytes.Buffer
	if err := HTML(&b, v, p, 80, Opts{}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, banned := range []string{"http://", "https://", "<script", "src=", "<link"} {
		if strings.Contains(out, banned) {
			t.Errorf("report must be self-contained, found %q", banned)
		}
	}
	for _, want := range []string{"prefers-color-scheme:dark", "Fastest growers", "team-b-ci/a", "&#43;14.0 GiB", "would evict", "sudo silo apply --yes", "&lt;script&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	// The page never prints a raw delete command: what it shows must be what apply would do, and a
	// copy-pasted `find ... -delete` or `docker volume rm` is not.
	for _, banned := range []string{"docker volume rm", "docker rmi", "-mindepth", "rm -rf", " -delete", "docker builder prune"} {
		if strings.Contains(out, banned) {
			t.Errorf("the page prints the raw command %q", banned)
		}
	}
	var txt bytes.Buffer
	PlanText(&txt, p, now)
	for _, banned := range []string{"docker volume rm", "docker rmi", "-mindepth", "rm -rf", " -delete", "docker builder prune"} {
		if strings.Contains(txt.String(), banned) {
			t.Errorf("silo plan prints the raw command %q", banned)
		}
	}
}

func TestHTMLFirstScanHasNoGrowth(t *testing.T) {
	cur := sample(20e9)
	var b bytes.Buffer
	p := plan.Build(cur, plan.Options{TargetPct: 80, Now: now})
	if err := HTML(&b, NewView(cur, nil), p, 80, Opts{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "growth columns are empty") {
		t.Error("first-scan notice missing")
	}
}

func TestScanTextShowsGrowthColumns(t *testing.T) {
	prev := sample(5e9)
	prev.Time = now.Add(-8 * 24 * time.Hour)
	var b bytes.Buffer
	ScanText(&b, NewView(sample(20e9), []*scan.Snapshot{prev}), 10)
	out := b.String()
	if !strings.Contains(out, "+14.0 GiB") || !strings.Contains(out, "unknown!") {
		t.Errorf("output:\n%s", out)
	}
}

func TestCollapseMergesBuildKitRecordsPerBuilder(t *testing.T) {
	mk := func(name, builder string, size int64, ageH int, used int) plan.Candidate {
		return plan.Candidate{Item: scan.Item{Name: name, Kind: scan.KindBuildCache, Builder: builder, Size: size, LastUsed: now.Add(-time.Duration(ageH) * time.Hour), UsageCount: used},
			Reclaim: size, CostBytes: map[bool]int64{true: size}[used > 0]}
	}
	vol := plan.Candidate{Item: scan.Item{Name: "v", Kind: scan.KindVolume}, Reclaim: 7}
	out := Collapse([]plan.Candidate{mk("a", "", 10, 5, 1), vol, mk("b", "", 20, 50, 0), mk("c", "ci", 5, 1, 1)}, now)
	if len(out) != 3 {
		t.Fatalf("rows = %d", len(out))
	}
	var def, ci *plan.Candidate
	for i := range out {
		switch out[i].Item.Builder {
		case "":
			if out[i].Item.Kind == scan.KindBuildCache {
				def = &out[i]
			}
		case "ci":
			ci = &out[i]
		}
	}
	if def.Reclaim != 30 || def.CostBytes != 10 || !strings.Contains(def.Item.Name, "2 records") || !def.Item.LastUsed.Equal(now.Add(-50*time.Hour)) {
		t.Errorf("default builder row = %+v", def)
	}
	if ci.Reclaim != 5 || !strings.Contains(ci.Item.Name, "1 records") {
		t.Errorf("ci row = %+v", ci)
	}
}

func TestHostPageSectionsLinksAndEscaping(t *testing.T) {
	cur := sample(20e9)
	cur.Items = append(cur.Items, scan.Item{ID: "volume:r", Name: "runner-t-project-101-concurrent-0-cache-ab", Kind: scan.KindVolume, Owner: "project-101", Size: 3e9, Mount: "/", Ref: "r", Labels: "project.id=101", LastUsed: now.Add(-48 * time.Hour)})
	cur.Host = "ci-<1>"
	cfg := config.Default()
	cfg.Budgets = []config.Budget{{Owner: "team-b", Bytes: 1e9, Enforce: true}}
	forecastPts := map[string][]forecast.Point{"/": {{T: now.Add(-3 * time.Hour), V: 80e9}, {T: now.Add(-2 * time.Hour), V: 85e9}, {T: now.Add(-1 * time.Hour), V: 88e9}, {T: now, V: 91e9}}}
	h := insight.Compute(cur, nil, nil, forecastPts, nil, cfg, now, 80)
	var b bytes.Buffer
	if err := HTML(&b, View{Snap: h.Snap, Prev: h.Prev, Week: h.Week}, h.Plan, h.Target, Opts{Insight: h, GitLab: "https://gitlab.example.com"}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"Owners against budget", "over by", "Days until full", "https://gitlab.example.com/projects/101", "ci-&lt;1&gt;", "Alerts", "prefers-color-scheme:dark"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, banned := range []string{"<script", "src=", "<link", "<div class=\"card"} {
		if strings.Contains(out, banned) {
			t.Errorf("found %q", banned)
		}
	}
	if strings.Contains(out, "ci-<1>") {
		t.Error("host name not escaped")
	}
}

func TestHostPageShowsLastCleanup(t *testing.T) {
	cur := sample(20e9)
	cur.LastApply = &scan.LastApply{Time: now.Add(-3 * time.Hour), Done: 2, Skipped: 1, Failed: 1, FreedBytes: 12 << 30,
		Actions: []string{"failed: docker volume rm 'x' (1 B): in use", "done: empty directory /var/lib/team-b-ci/a (12.0 GiB)"}}
	p := plan.Build(cur, plan.Options{TargetPct: 80, Now: now})
	var b bytes.Buffer
	if err := HTML(&b, NewView(cur, nil), p, 80, Opts{}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"Last eviction 3h ago", "12.0 GiB freed, 2 done, 1 skipped, 1 failed", "empty directory /var/lib/team-b-ci/a"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	cur.LastApply = nil
	b.Reset()
	HTML(&b, NewView(cur, nil), p, 80, Opts{})
	if !strings.Contains(b.String(), "No eviction has run on this host yet") {
		t.Error("no eviction must say so")
	}
	// apply ran every 5 minutes and found every disk above its reserve: the page says so instead of "no cleanup"
	cur.LastCheck = &scan.LastCheck{Time: now.Add(-3 * time.Minute), Result: scan.CheckOK,
		Disks: []scan.DiskCheck{{Mount: "/", Free: 77 << 30, Keep: 26 << 30}}}
	b.Reset()
	HTML(&b, NewView(cur, nil), p, 80, Opts{})
	want := "last check " + cur.LastCheck.Time.Local().Format("15:04") + " (3m ago): all disks above reserve (/ 77.0 GiB free, keeps 26.0 GiB)"
	if !strings.Contains(b.String(), want) {
		t.Errorf("missing %q in\n%s", want, b.String())
	}
	cur.LastCheck = &scan.LastCheck{Time: now.Add(-3 * time.Minute), Result: scan.CheckError, Detail: "docker api: refused"}
	b.Reset()
	HTML(&b, NewView(cur, nil), p, 80, Opts{})
	if !strings.Contains(b.String(), "FAILED: docker api: refused") {
		t.Error("a failed check must say so")
	}
	cur.LastCheck = &scan.LastCheck{Time: now.Add(-3 * time.Minute), Result: scan.CheckBelow, Detail: "a disk is below its reserve and the plan picks nothing apply may evict"}
	b.Reset()
	HTML(&b, NewView(cur, nil), p, 80, Opts{})
	if !strings.Contains(b.String(), "a disk is below its reserve and nothing could be evicted") || !CheckBad(cur.LastCheck) {
		t.Error("a check that found no room must say so in the warning colour")
	}
}

func TestPageMarksInUseNoatimeAndUnenforcedBudgets(t *testing.T) {
	cur := sample(20e9)
	cur.Items[0].InUse = true
	cur.Items[1].NoAtime = true
	cur.Items[1].LastUsed = now.Add(-30 * 24 * time.Hour)
	var b bytes.Buffer
	if err := HTML(&b, NewView(cur, nil), plan.Build(cur, plan.Options{Now: now}), 0, Opts{}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"in use (mounted by a running container)", "last use unknown: noatime"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestHTMLShowsHeadroomBurstEvictionsAndBucketPicks(t *testing.T) {
	cur := sample(20e9)
	cur.Disks[0].Burst = 6 << 30
	cur.Items[0].Evict = "files"
	cur.Items[0].Idle = nil
	for _, c := range scan.IdleCutoffs {
		cur.Items[0].Idle = append(cur.Items[0].Idle, scan.IdleBucket{Hours: int(c / time.Hour), Bytes: 20e9})
	}
	cur.Evictions = []scan.Eviction{{Time: now.Add(-time.Hour), Mount: "/", Hours: 720, Bytes: 3 << 30}, {Time: now.Add(-2 * time.Hour), Mount: "/", Hours: 168, Bytes: 1 << 30}}
	cfg := config.Default()
	p := plan.Build(cur, plan.Options{Headrooms: plan.Headrooms(cfg, cur.Disks), ProtectRecent: 2 * time.Hour, Now: now, IncludeUnknown: true})
	var b bytes.Buffer
	if err := HTML(&b, NewView(cur, nil), p, 0, Opts{}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"keeps &gt;= 10.0 GiB free (largest burst 6.0 GiB)", "<dt>Evicted, 7 d</dt><dd>4.0 GiB (&gt;=30d 3.0 GiB, &gt;=7d 1.0 GiB)", "Cleanup plan"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(out, "keeps &gt;= 13.0 GiB") && !strings.Contains(out, "keeps &gt;= 10.0 GiB") {
		t.Errorf("headroom line")
	}
}

func TestCapOwnersKeepsLargestAndEnforced(t *testing.T) {
	var st []insight.OwnerInfo
	for i := 0; i < 20; i++ {
		var o insight.OwnerInfo
		o.Owner, o.Total = string(rune('a'+i)), int64(100-i)<<30
		st = append(st, o)
	}
	st[17].Enforced = true // small, but enforced: always shown
	shown, more, total := capOwners(st, 12)
	if len(shown) != 13 || more != 7 || shown[12].Owner != "r" {
		t.Fatalf("shown %d more %d last %s", len(shown), more, shown[len(shown)-1].Owner)
	}
	var want int64
	for i := 12; i < 20; i++ {
		if i != 17 {
			want += int64(100-i) << 30
		}
	}
	if total != want {
		t.Fatalf("total %d want %d", total, want)
	}
	if s, m, _ := capOwners(st[:5], 12); len(s) != 5 || m != 0 {
		t.Fatalf("few owners: %d %d", len(s), m)
	}
}

// ciFixture is two runner hosts with jobs, checkouts and pre-warm records: the input of the CI speed section.
func ciFixture() (sb, t1 ci.HostData) {
	mk := func(host string, items []scan.Item, js []jobs.Job) ci.HostData {
		return ci.HostData{Name: host, Jobs: js, Snap: &scan.Snapshot{Host: host, Time: now, Items: items}}
	}
	job := func(id int64, host string, d float64) jobs.Job {
		return jobs.Job{ID: id, Project: "acme/android-app", ProjectID: 7, Status: "success", DurationS: d, Runner: "r-" + host, RunnerName: "runner-" + host, Time: now.Add(-time.Hour)}
	}
	var sbJobs, t1Jobs []jobs.Job
	for i := 0; i < 10; i++ { // ten passing jobs a side: the least a verdict needs
		sbJobs = append(sbJobs, job(int64(i+1), "ci-1", []float64{110, 115, 120}[i%3]))
		t1Jobs = append(t1Jobs, job(int64(i+20), "ci-2", []float64{8, 8, 9}[i%3]))
	}
	sbJobs = append(sbJobs, jobs.Job{ID: 99, Project: "acme/android-app", ProjectID: 7, Status: "success", DurationS: 400, Runner: "r-db", RunnerName: "ci-1-docker", Time: now.Add(-time.Hour)})
	sb = mk("ci-1", []scan.Item{
		{Kind: scan.KindDir, Sub: "job-cache", Identity: "go-build/build", Size: 28 << 30, LastUsed: now.Add(-time.Hour)},
		{Kind: scan.KindDir, Name: "runner-builds/r-ci-1", Path: "/home/gitlab-runner/builds/r-ci-1", Checkouts: []scan.Checkout{{Path: "0/acme/android-app", Size: 2 << 30, LastUsed: now.Add(-time.Hour)}}},
		{Kind: scan.KindImage, Ref: "golang:1.24", Tags: []string{"golang:1.24"}},
	}, sbJobs)
	sb.Snap.Prewarm = []scan.PrewarmEntry{{Time: now.Add(-10 * time.Minute), Image: "golang:1.24", Outcome: scan.PrewarmPulled, Seconds: 41}}
	t1 = mk("ci-2", []scan.Item{{Kind: scan.KindDir, Sub: "job-cache", Identity: "go-build/build", Size: 28 << 30, Remote: "virtiofs"},
		{Kind: scan.KindDir, Name: "runner-builds/r-ci-2", Path: "/home/gitlab-runner/builds/r-ci-2"}}, t1Jobs)
	t1.Snap.Prewarm = []scan.PrewarmEntry{{Time: now.Add(-time.Hour), Image: "node:22", Outcome: scan.PrewarmFailed, Detail: "pull access denied"}}
	return sb, t1
}

func TestJobTimesAndCachesShowProjectsWarmthDuplicatesAndPrewarm(t *testing.T) {
	sb, t1 := ciFixture()
	opts := FleetOpts{GitLab: "https://gitlab.example.com/", CI: []ci.HostData{sb, t1}, Pools: map[string][]string{"shell": {"runner-ci-1", "runner-ci-2"}}, Prewarm: map[string][]string{"ci-1": {"docker.io/library/golang:1.24"}, "ci-2": {"node:22"}}}
	jt := JobTimes(now, opts)
	if len(jt.Projects) != 1 || len(jt.Projects[0].Pools) != 2 || !strings.HasSuffix(jt.Projects[0].Link, "/projects/7") {
		t.Fatalf("%+v", jt.Projects)
	}
	shell, none := jt.Projects[0].Pools[0], jt.Projects[0].Pools[1]
	if shell.Heading != "pool shell" || none.Heading != "in no pool (not compared)" {
		t.Errorf("%q, %q", shell.Heading, none.Heading)
	}
	slow, fast, docker := shell.Lines[0], shell.Lines[1], none.Lines[0]
	if slow.Runner != "runner-ci-1" || slow.P50S != 115 || slow.P90S != 120 || !slow.Slow || fast.P50S != 8 || fast.Slow || docker.P50S != 400 || docker.Slow {
		t.Errorf("%+v\n%+v\n%+v", slow, fast, docker)
	}
	if !(0 < fast.Left && fast.Left < slow.Left && slow.Left < docker.Left && docker.Left+docker.Width == 100) {
		t.Errorf("one log scale, up to the slowest p90: %.1f %.1f %.1f+%.1f", fast.Left, slow.Left, docker.Left, docker.Width)
	}
	if len(jt.Slow) != 1 || jt.Slow[0].Note != "slower on runner-ci-1 (ci-1): p50 1m 55s is 14.4x the p50 8s on runner-ci-2 (ci-2)" {
		t.Errorf("%+v", jt.Slow)
	}
	c := Caches(now, opts)
	if len(c.Warm) != 1 || c.Warm[0].Cold != "cold on ci-2 (checkout)" || c.Warm[0].Cells[0].Kept != "checkout 2.0 GiB" || c.Warm[0].Cells[1].Kept != "" {
		t.Errorf("%+v", c.Warm)
	}
	if len(c.Dups) != 1 || c.Dups[0].Identity != "go-build/build" || c.Dups[0].Total != "28.0 GiB" || !strings.Contains(c.Dups[0].Shared, "ci-2 sees the same bytes") {
		t.Errorf("the shared Go cache must be counted once: %+v", c.Dups)
	}
	if len(c.Prewarm) != 2 || c.Prewarm[0].State != "pulled in 41 s" || !c.Prewarm[1].Bad || c.Prewarm[1].State != "pull failed: pull access denied" {
		t.Errorf("%+v", c.Prewarm)
	}
}

func TestCachesShowTheBuildCachePerProject(t *testing.T) {
	hd := []ci.HostData{{Name: "ci-1", Jobs: []jobs.Job{
		{ID: 2, ProjectID: 7, Project: "kpi/backend", Time: now.Add(-time.Hour)},
		{ID: 1, ProjectID: 7, Project: "kpi/old-name", Time: now.Add(-48 * time.Hour)}},
		Running: []jobs.Taken{{ID: 3, ProjectID: 8, Project: "zebra/secret", Time: now}}}}
	in := []buildcache.ProjectStats{
		{Namespace: "p7", Proto: "go", Hits: 3, Misses: 1, Puts: 2, Rejected: 1, Entries: 5, Bytes: 1 << 20},
		{Namespace: "p7_branch", Proto: "go", Bytes: 3 << 20},
		{Namespace: "p8", Proto: "gradle", Bytes: 2 << 20},
		{Namespace: "p99", Proto: "go", Bytes: 10},
		{Namespace: "stray", Proto: "go", Bytes: 5},
	}
	names := func(pg CachesPage) string {
		var out []string
		for _, r := range pg.BuildCacheProjects {
			out = append(out, r.Project+"="+r.Proto)
		}
		return strings.Join(out, ", ")
	}
	pg := Caches(now, FleetOpts{GitLab: "https://gitlab.example.com", CI: hd, BuildCacheProjects: in})
	if got := names(pg); got != "kpi/backend (branch)=go, zebra/secret=gradle, kpi/backend=go, p99=go, stray=go" {
		t.Errorf("the largest first, by path where a job says it: %s", got)
	}
	if r := pg.BuildCacheProjects[2]; r != (buildCacheProjRow{Project: "kpi/backend", Link: "https://gitlab.example.com/projects/7", Proto: "go",
		Entries: "5", Size: "1.0 MiB", Hits: "3", Misses: "1", Rate: "75%", Puts: "2", Rejected: "1"}) {
		t.Errorf("%+v", r)
	}
	if in[0].Namespace != "p7" {
		t.Error("the caller's list was sorted in place")
	}

	// One team: neither another's project nor one that nobody has named.
	own := NewOwn(func(p string) bool { return strings.HasPrefix(p, "kpi/") }, hd, nil)
	pg = Caches(now, FleetOpts{CI: own.Only(hd), BuildCacheProjects: own.BuildCacheProjects(in)})
	if got := names(pg); got != "kpi/backend (branch)=go, kpi/backend=go" {
		t.Errorf("under ui_projects: %s", got)
	}
	var all *Own
	if got := all.BuildCacheProjects(in); len(got) != len(in) {
		t.Errorf("without ui_projects everything shows: %+v", got)
	}
}

// Without gitlab_url the pages name projects but never link them.
func TestProjectLinksNeedAGitLabURL(t *testing.T) {
	if got := projectURL("", "101"); got != "" {
		t.Errorf("no base: %q", got)
	}
	if got := projectURL("https://gitlab.example.com/", "101"); got != "https://gitlab.example.com/projects/101" {
		t.Errorf("trailing slash: %q", got)
	}
	if got := projLink("https://gitlab.example.com", 0); got != "" {
		t.Errorf("no project id: %q", got)
	}
	cur := sample(20e9)
	cur.Items = append(cur.Items, scan.Item{ID: "volume:r", Name: "runner-t-project-101-concurrent-0-cache-ab", Kind: scan.KindVolume, Owner: "project-101", Size: 3e9, Mount: "/", Ref: "r", Labels: "project.id=101", LastUsed: now.Add(-48 * time.Hour)})
	h := insight.Compute(cur, nil, nil, nil, nil, config.Default(), now, 80)
	var b bytes.Buffer
	if err := HTML(&b, View{Snap: h.Snap, Prev: h.Prev, Week: h.Week}, h.Plan, h.Target, Opts{Insight: h}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "/projects/") {
		t.Error("project link rendered without a GitLab URL")
	}
}
