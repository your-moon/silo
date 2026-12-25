package plan

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

const GB = int64(1e9)

func disk(usedGB, sizeGB int64) scan.Disk {
	return scan.Disk{Mount: "/", FS: "ext4", Size: sizeGB * GB, Used: usedGB * GB, Free: (sizeGB - usedGB) * GB}
}

func item(name string, sizeGB int64, ageH int) scan.Item {
	return scan.Item{
		ID: "x:" + name, Name: name, Ref: name, Kind: scan.KindImage, Owner: "team-b", Size: sizeGB * GB,
		LastUsed: now.Add(-time.Duration(ageH) * time.Hour), Mount: "/",
	}
}

func snap(d scan.Disk, items ...scan.Item) *scan.Snapshot {
	return &scan.Snapshot{Time: now, Disks: []scan.Disk{d}, Items: items}
}

func opts(target float64) Options {
	return Options{TargetPct: target, ProtectRecent: 2 * time.Hour, Now: now, Keep: keep("node:*", "mcr.microsoft.com/playwright:*")}
}

func keep(images ...string) Keeper {
	path := writeCfg(images)
	cfg, err := config.Load(path)
	if err != nil {
		panic(err)
	}
	return cfg
}

func names(cs []Candidate) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.Item.Name)
	}
	return strings.Join(n, ",")
}

func TestPicksLeastRecentlyUsedUntilTarget(t *testing.T) {
	s := snap(disk(90, 100),
		item("new", 5, 24), item("old", 5, 24*30), item("mid", 5, 24*7), item("older", 5, 24*60))
	p := Build(s, opts(75)) // need 15 GB
	dp := p.Disks[0]
	if got := names(dp.Picked); got != "older,old,mid" {
		t.Fatalf("picked = %s", got)
	}
	if dp.Reclaim != 15*GB || dp.ProjectedPct != 75 || !dp.Reachable {
		t.Errorf("reclaim=%d projected=%v reachable=%v", dp.Reclaim, dp.ProjectedPct, dp.Reachable)
	}
}

func TestOrphansBeforeUsedEvenWhenNewer(t *testing.T) {
	orphan := item("orphan-vol", 2, 24)
	orphan.Dangling = true
	s := snap(disk(90, 100), item("ancient", 20, 24*90), orphan)
	dp := Build(s, opts(87)).Disks[0] // need 3 GB
	if got := names(dp.Picked); got != "orphan-vol,ancient" {
		t.Fatalf("picked = %s", got)
	}
}

func TestUnderTargetProposesNothing(t *testing.T) {
	dp := Build(snap(disk(50, 100), item("a", 5, 999)), opts(70)).Disks[0]
	if dp.Over || len(dp.Picked) != 0 || len(dp.Commands) != 0 {
		t.Errorf("%+v", dp)
	}
}

func TestProtections(t *testing.T) {
	inUse := item("in-use", 10, 999)
	inUse.InUse = true
	stopped := item("stopped", 10, 999)
	stopped.InUse, stopped.Stopped = true, true
	recent := item("recent", 10, 1)
	kept := item("node:22", 10, 999)
	kept.Ref = "node:22"
	pw := item("mcr.microsoft.com/playwright:v1.50", 10, 999)
	unknown := item("mystery", 10, 999)
	unknown.Owner = scan.OwnerUnknown
	ok := item("fine", 1, 999)

	dp := Build(snap(disk(99, 100), inUse, stopped, recent, kept, pw, unknown, ok), opts(10)).Disks[0]
	if got := names(dp.Picked); got != "fine" {
		t.Fatalf("picked = %s, want only fine", got)
	}
	if dp.Reachable || dp.Gap != 88*GB {
		t.Errorf("must report the gap: reachable=%v gap=%d", dp.Reachable, dp.Gap)
	}
	reasons := map[string]string{}
	for _, e := range dp.Protected {
		reasons[e.Item.Name] = e.Reason
	}
	for name, frag := range map[string]string{
		"in-use": "running", "stopped": "stopped container", "recent": "protect-recent",
		"node:22": "keep rule", "mcr.microsoft.com/playwright:v1.50": "keep rule", "mystery": "owner unknown",
	} {
		if !strings.Contains(reasons[name], frag) {
			t.Errorf("%s: reason %q lacks %q", name, reasons[name], frag)
		}
	}
}

func TestIncludeUnknownAllowsUnknownOwner(t *testing.T) {
	u := item("mystery", 10, 999)
	u.Owner = scan.OwnerUnknown
	o := opts(50)
	o.IncludeUnknown = true
	if got := names(Build(snap(disk(60, 100), u), o).Disks[0].Picked); got != "mystery" {
		t.Errorf("picked = %q", got)
	}
}

func TestProtectRecentBoundary(t *testing.T) {
	just := item("just-outside", 1, 2) // exactly 2h old: not inside the window
	young := item("inside", 1, 1)
	dp := Build(snap(disk(99, 100), just, young), opts(10)).Disks[0]
	if got := names(dp.Picked); got != "just-outside" {
		t.Errorf("picked = %s", got)
	}
}

func TestUnknownLastUsedIsNotACandidateUnlessAsked(t *testing.T) {
	noAge := item("no-age", 5, 0)
	noAge.LastUsed = time.Time{}
	known := item("known", 5, 999)
	s := snap(disk(99, 100), noAge, known)
	dp := Build(s, opts(10)).Disks[0]
	if got := names(dp.Picked); got != "known" {
		t.Fatalf("picked = %s", got)
	}
	if !strings.Contains(dp.Protected[0].Reason, "last used unknown") {
		t.Errorf("reason = %q", dp.Protected[0].Reason)
	}
	o := opts(10)
	o.IncludeUnknown = true
	if got := names(Build(s, o).Disks[0].Picked); got != "known,no-age" {
		t.Errorf("with --include-unknown picked = %s (unknown ranks after known)", got)
	}
}

func TestSharedBuildCacheNeverCountsAsReclaimable(t *testing.T) {
	sh := item("shared-rec", 30, 999)
	sh.Kind, sh.Shared, sh.UsageCount = scan.KindBuildCache, true, 3
	own := item("own-rec", 5, 999)
	own.Kind, own.UsageCount = scan.KindBuildCache, 3
	dp := Build(snap(disk(90, 100), sh, own), opts(70)).Disks[0] // need 20 GB
	if got := names(dp.Picked); got != "own-rec" {
		t.Fatalf("picked = %s", got)
	}
	if dp.Reclaim != 5*GB || dp.Reachable || dp.Gap != 15*GB {
		t.Errorf("reclaim=%d reachable=%v gap=%d: shared bytes must not be promised", dp.Reclaim, dp.Reachable, dp.Gap)
	}
}

func TestKeepRuleMatchesAnyTagAndRmiNamesAllTags(t *testing.T) {
	multi := item("registry/app:old (+1 tags)", 5, 999)
	multi.Tags = []string{"registry/app:old", "node:22"}
	multi.Ref = "registry/app:old"
	dp := Build(snap(disk(99, 100), multi), opts(10)).Disks[0]
	if len(dp.Picked) != 0 || dp.Protected[0].Reason != "keep rule" {
		t.Fatalf("an image carrying a kept tag must be protected: %+v", dp)
	}
	multi.Tags = []string{"registry/app:old", "registry/app:older"}
	dp = Build(snap(disk(99, 100), multi), opts(10)).Disks[0]
	if len(dp.Commands) != 1 || dp.Commands[0] != "docker rmi 'registry/app:old' 'registry/app:older'" {
		t.Errorf("commands = %v", dp.Commands)
	}
}

func TestZeroSizeAndOtherDiskIgnored(t *testing.T) {
	z := item("dup-tag", 0, 999)
	other := item("elsewhere", 50, 999)
	other.Mount = "/srv/ci/data"
	dp := Build(snap(disk(90, 100), z, other, item("real", 20, 999)), opts(80)).Disks[0]
	if got := names(dp.Picked); got != "real" {
		t.Errorf("picked = %s", got)
	}
}

func TestDiskFilterAndUnassigned(t *testing.T) {
	s := snap(disk(90, 100), item("a", 20, 999))
	s.Disks = append(s.Disks, scan.Disk{Mount: "/srv/ci/data", Size: 100 * GB, Used: 99 * GB, Free: GB})
	lost := item("lost", 5, 999)
	lost.Mount = ""
	s.Items = append(s.Items, lost)
	o := opts(80)
	o.Disk = "/"
	p := Build(s, o)
	if len(p.Disks) != 1 || p.Disks[0].Disk.Mount != "/" {
		t.Fatalf("disks = %+v", p.Disks)
	}
	if len(p.Unassigned) != 1 || p.Unassigned[0].Item.Name != "lost" {
		t.Errorf("unassigned = %+v", p.Unassigned)
	}
}

func TestCommandsAndCost(t *testing.T) {
	img := item("registry.example/app:1.0", 3, 999)
	unt := item("<untagged> abc", 1, 999)
	unt.Dangling, unt.Ref = true, "abc123"
	vol := item("pgdata_x", 2, 999)
	vol.Kind, vol.Dangling = scan.KindVolume, true
	rvol := item("runner-tok-cache-aa", 2, 999)
	rvol.Kind, rvol.Owner = scan.KindVolume, "project-7"
	dir := item("team-b-ci/a", 2, 999)
	dir.Kind, dir.Path, dir.Sub = scan.KindDir, "/var/lib/it's", "job-cache"
	proxy := item("athens", 2, 999)
	proxy.Kind, proxy.Sub = scan.KindDir, "proxy"
	bc := item("bc1", 1, 72)
	bc.Kind, bc.UsageCount = scan.KindBuildCache, 2

	dp := Build(snap(disk(99, 100), img, unt, vol, rvol, dir, proxy, bc), opts(1)).Disks[0]
	joined := strings.Join(dp.Commands, "\n")
	for _, want := range []string{
		"docker rmi 'registry.example/app:1.0'", "docker rmi 'abc123'", "docker volume rm 'pgdata_x'",
		`find '/var/lib/it'\''s' -mindepth 1 -delete`, "docker builder prune --force --filter until=72h",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("commands lack %q:\n%s", want, joined)
		}
	}
	cost := map[string]string{}
	bytes := map[string]int64{}
	for _, c := range dp.Picked {
		cost[c.Item.Name], bytes[c.Item.Name] = c.Cost, c.CostBytes
	}
	if bytes["<untagged> abc"] != 0 || bytes["pgdata_x"] != 0 {
		t.Errorf("orphans must cost 0: %v", bytes)
	}
	if bytes["registry.example/app:1.0"] != 3*GB || !strings.Contains(cost["registry.example/app:1.0"], "pulls") {
		t.Errorf("image cost = %q %d", cost["registry.example/app:1.0"], bytes["registry.example/app:1.0"])
	}
	if !strings.Contains(cost["runner-tok-cache-aa"], "cold cache") || !strings.Contains(cost["athens"], "upstream") || !strings.Contains(cost["team-b-ci/a"], "cold rebuild") {
		t.Errorf("costs = %v", cost)
	}
}

func TestBuildxBuilderPruneCommand(t *testing.T) {
	bc := item("bc", 5, 50)
	bc.Kind, bc.Builder, bc.UsageCount = scan.KindBuildCache, "ci-remote", 1
	dp := Build(snap(disk(99, 100), bc), opts(50)).Disks[0]
	if len(dp.Commands) != 1 || !strings.HasPrefix(dp.Commands[0], "docker buildx prune --builder 'ci-remote' --force --filter until=50h") {
		t.Errorf("commands = %v", dp.Commands)
	}
}

func TestTargetMathExact(t *testing.T) {
	// 1000 GB disk at 80% used: target 70% needs exactly 100 GB freed.
	dp := Build(snap(disk(800, 1000), item("a", 100, 999), item("b", 50, 999)), opts(70)).Disks[0]
	if dp.Need != 100*GB {
		t.Errorf("need = %d", dp.Need)
	}
	if got := names(dp.Picked); got != "a" && got != "a,b" {
		t.Errorf("picked = %s", got)
	}
	if dp.Reclaim < dp.Need {
		t.Errorf("reclaim %d below need %d", dp.Reclaim, dp.Need)
	}
}

func writeCfg(images []string) string {
	dir, err := os.MkdirTemp("", "silo-test")
	if err != nil {
		panic(err)
	}
	var b strings.Builder
	b.WriteString("keep:\n")
	for _, i := range images {
		b.WriteString("  - image: '" + i + "'\n")
	}
	p := dir + "/c.yaml"
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		panic(err)
	}
	return p
}

func TestPartiallyReadableDirIsNeverProposed(t *testing.T) {
	d := item("buildkit", 1, 999)
	d.Kind, d.Path, d.Partial = scan.KindDir, "/srv/ci/data/buildkit", true
	dp := Build(snap(disk(99, 100), d), opts(10)).Disks[0]
	if len(dp.Picked) != 0 || !strings.Contains(dp.Protected[0].Reason, "unreadable") {
		t.Errorf("%+v", dp)
	}
}

func TestBuildCachePruneFilterRoundsDownSoNewestPickedIsPruned(t *testing.T) {
	bc := item("bc", 5, 0)
	bc.Kind, bc.UsageCount = scan.KindBuildCache, 1
	bc.LastUsed = now.Add(-2*time.Hour - 18*time.Minute) // 2.3h
	dp := Build(snap(disk(99, 100), bc), opts(50)).Disks[0]
	if len(dp.Commands) != 1 || !strings.Contains(dp.Commands[0], "until=2h ") {
		t.Errorf("commands = %v, want until=2h (until=3h would skip the 2.3h-old record)", dp.Commands)
	}
}

func owned(name, owner string, sizeGB int64, ageH int) scan.Item {
	it := item(name, sizeGB, ageH)
	it.Owner = owner
	return it
}

func bopts(max int64) Options {
	o := opts(99)
	o.Budgets = []config.Budget{{Owner: "team-b", Bytes: max * GB, Enforce: true}, {Owner: "*", Bytes: 100 * GB, Enforce: true}}
	return o
}

func TestBudgetPicksOwnersOwnLRUUntilUnder(t *testing.T) {
	s := snap(disk(50, 100),
		owned("t-new", "team-b", 10, 24), owned("t-old", "team-b", 10, 24*30), owned("t-mid", "team-b", 10, 24*7),
		owned("v-ancient", "team-c", 10, 24*90))
	p := Build(s, bopts(15)) // team-b holds 30, budget 15: free 15 => two items
	if len(p.Budgets) != 1 || p.Budgets[0].Owner != "team-b" {
		t.Fatalf("%+v", p.Budgets)
	}
	if got := names(p.Budgets[0].Picked); got != "t-old,t-mid" {
		t.Fatalf("picked %s (must be only team-b's, oldest first)", got)
	}
	if !p.Budgets[0].Reachable || p.Budgets[0].Reclaim != 20*GB {
		t.Fatalf("%+v", p.Budgets[0])
	}
}

func TestBudgetWithinNothingAndOffByDefault(t *testing.T) {
	s := snap(disk(50, 100), owned("a", "team-b", 10, 24*30))
	if p := Build(s, bopts(10)); len(p.Budgets) != 0 {
		t.Fatal("exactly at budget must not propose")
	}
	o := bopts(1)
	o.Budgets = nil
	if p := Build(s, o); len(p.Budgets) != 0 {
		t.Fatal("no --budgets, no budget plan")
	}
}

func TestBudgetKeepsProtections(t *testing.T) {
	inUse := owned("busy", "team-b", 10, 24*30)
	inUse.InUse = true
	recent := owned("fresh", "team-b", 10, 0)
	keepIt := owned("node:22", "team-b", 10, 24*30)
	s := snap(disk(50, 100), inUse, recent, keepIt, owned("ok", "team-b", 3, 24*30))
	p := Build(s, bopts(5))
	bp := p.Budgets[0]
	if got := names(bp.Picked); got != "ok" {
		t.Fatalf("picked %s: in use, recent and keep-rule items must stay", got)
	}
	if bp.Reachable || bp.Gap != 33*GB-5*GB-3*GB {
		t.Fatalf("gap %d reachable %v", bp.Gap, bp.Reachable)
	}
}

func TestBudgetCountsDiskPlanPicksOnce(t *testing.T) {
	s := snap(disk(90, 100), owned("a", "team-b", 20, 24*60), owned("b", "team-b", 20, 24*30))
	o := bopts(25)
	o.TargetPct = 70 // disk plan frees 20 GB with "a"
	p := Build(s, o)
	if got := names(p.Disks[0].Picked); got != "a" {
		t.Fatalf("disk picked %s", got)
	}
	// team-b is 40, minus 20 already picked = 20 <= 25: no budget picks
	if len(p.Budgets) != 0 {
		t.Fatalf("double counted: %+v", p.Budgets)
	}
}

func TestVetoProtectsInsteadOfPicking(t *testing.T) {
	// Two equally eligible dirs; the vetoed one must not use up the reclaim target.
	a := scan.Item{ID: "a", Name: "a", Kind: scan.KindDir, Path: "/p/a", Owner: "o", Size: 10e9, Mount: "/", LastUsed: now.Add(-72 * time.Hour)}
	b := scan.Item{ID: "b", Name: "b", Kind: scan.KindDir, Path: "/p/b", Owner: "o", Size: 10e9, Mount: "/", LastUsed: now.Add(-48 * time.Hour)}
	o := opts(1)
	o.Veto = func(it scan.Item) string {
		if it.Path == "/p/a" {
			return "measure only"
		}
		return ""
	}
	dp := Build(snap(disk(50, 100), a, b), o).Disks[0]
	if len(dp.Picked) != 1 || dp.Picked[0].Item.ID != "b" {
		t.Fatalf("picked %+v", dp.Picked)
	}
	if len(dp.Protected) != 1 || dp.Protected[0].Reason != "measure only" {
		t.Fatalf("protected %+v", dp.Protected)
	}
}

func TestServiceOnlyMount(t *testing.T) {
	at := func(name, mount, service string) scan.Item {
		it := item(name, 5, 24*30)
		it.Mount, it.Service = mount, service
		return it
	}
	s := &scan.Snapshot{Time: now, Disks: []scan.Disk{disk(90, 100), disk(90, 100), disk(90, 100), disk(90, 100)}, Items: []scan.Item{
		at("img", "/", ""), at("mirror", "/", "registry-mirror"), // a service next to ordinary caches
		at("buildkit", "/kvm/buildkit", "buildkit"), at("athens", "/kvm/buildkit", "athens"),
		at("cache", "/data", ""), at("nowhere", "", "")}}
	for i, m := range []string{"/", "/kvm/buildkit", "/data", "/empty"} {
		s.Disks[i].Mount = m
	}
	want := map[string]bool{"/": false, "/kvm/buildkit": true, "/data": false, "/empty": false, "/unknown": false}
	for m, w := range want {
		if got := IsServiceOnlyMount(s, m); got != w {
			t.Errorf("%s: %v", m, got)
		}
	}
	if got := ServiceOnlyMounts(s); len(got) != 1 || got[0] != "/kvm/buildkit" {
		t.Errorf("%v", got)
	}
	for _, d := range Build(s, opts(75)).Disks {
		if d.ServiceOnly != want[d.Disk.Mount] {
			t.Errorf("plan of %s: ServiceOnly %v", d.Disk.Mount, d.ServiceOnly)
		}
		if d.ServiceOnly && (len(d.Picked) != 0 || !d.Over || d.Reachable) {
			t.Errorf("the plan still says how the disk is, and picks nothing: %+v", d)
		}
	}
}
