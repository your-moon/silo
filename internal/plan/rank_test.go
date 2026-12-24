package plan

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
)

const GiB = int64(1 << 30)

func TestNewHeadroom(t *testing.T) {
	cases := []struct {
		name                 string
		minFree, burst, size int64
		wantKeep, wantHyst   int64
	}{
		{"no history: min_free", 10 * GiB, 0, 200 * GiB, 10 * GiB, 5 * GiB},
		{"small burst: min_free wins", 10 * GiB, 4 * GiB, 200 * GiB, 10 * GiB, 5 * GiB},
		{"big burst: 1.5 x burst", 10 * GiB, 20 * GiB, 200 * GiB, 30 * GiB, 30 * GiB / 4},
		{"hysteresis floor 5GiB", 12 * GiB, 0, 200 * GiB, 12 * GiB, 5 * GiB},
		{"hysteresis quarter of keep", 40 * GiB, 0, 400 * GiB, 40 * GiB, 10 * GiB},
		{"clamped to half a tiny disk", 10 * GiB, 0, 16 * GiB, 8 * GiB, 5 * GiB},
	}
	for _, c := range cases {
		h := NewHeadroom(c.minFree, c.burst, c.size)
		if h.Keep != c.wantKeep || h.Hysteresis != c.wantHyst {
			t.Errorf("%s: keep %d hyst %d, want %d %d", c.name, h.Keep, h.Hysteresis, c.wantKeep, c.wantHyst)
		}
	}
}

func TestNeedFreeActsOnlyBelowHeadroomAndStopsAfterHysteresis(t *testing.T) {
	h := NewHeadroom(10*GiB, 0, 200*GiB) // keep 10, hyst 5
	for free, want := range map[int64]int64{
		50 * GiB: 0, 11 * GiB: 0, 10 * GiB: 0, // at the headroom: nothing
		10*GiB - 1: 5*GiB + 1, // one byte below: free back to keep+hyst
		4 * GiB:    11 * GiB, 0: 15 * GiB,
	} {
		if got := h.NeedFree(free); got != want {
			t.Errorf("free %d: need %d, want %d", free, got, want)
		}
	}
}

func TestNeedBytesCapIsOptionalAndIndependent(t *testing.T) {
	d := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 90 * GiB, Free: 10 * GiB}
	h := NewHeadroom(5*GiB, 0, 100*GiB)
	if got := NeedBytes(d, &h, 0); got != 0 {
		t.Errorf("free 10 >= keep 5, cap off: %d", got)
	}
	if got := NeedBytes(d, &h, 80); got != 10*GiB {
		t.Errorf("cap 80 on 90 used: %d", got)
	}
	if got := NeedBytes(d, nil, 0); got != 0 {
		t.Errorf("nothing configured: %d", got)
	}
	d2 := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 97 * GiB, Free: 3 * GiB}
	if got := NeedBytes(d2, &h, 99); got != 7*GiB { // headroom: 5+5-3
		t.Errorf("headroom larger than cap: %d", got)
	}
}

func dirItem(name string, evict string, idle ...int64) scan.Item {
	// idle holds bytes for the 2h,1d,3d,7d,14d,30d buckets (cumulative)
	it := scan.Item{ID: "dir:/c/" + name, Name: name, Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/c/" + name,
		Mount: "/", Evict: evict, LastUsed: now.Add(-10 * time.Minute), Size: idle[0]}
	for i, c := range scan.IdleCutoffs {
		it.Idle = append(it.Idle, scan.IdleBucket{Hours: int(c / time.Hour), Bytes: idle[i]})
	}
	return it
}

func headroomOpts(h Headroom) Options {
	return Options{Headrooms: map[string]Headroom{"/": h}, ProtectRecent: 2 * time.Hour, Now: now}
}

func TestPlanActsOnlyBelowHeadroom(t *testing.T) {
	it := dirItem("go", "files", 50*GiB, 40*GiB, 30*GiB, 20*GiB, 10*GiB, 5*GiB)
	h := NewHeadroom(10*GiB, 0, 100*GiB)
	above := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 90 * GiB, Free: 10 * GiB}
	if dp := Build(snap(above, it), headroomOpts(h)).Disks[0]; dp.Over || len(dp.Picked) != 0 {
		t.Errorf("free == headroom acted: %+v", dp.Picked)
	}
	below := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 91 * GiB, Free: 9 * GiB}
	dp := Build(snap(below, it), headroomOpts(h)).Disks[0]
	if !dp.Over || dp.Need != 6*GiB { // keep 10 + hyst 5 - free 9
		t.Fatalf("need %d over %v", dp.Need, dp.Over)
	}
}

// 2026-12-24: a disk 2.2 GiB below its reserve had 4.4 GiB of Go build files idle for a day. The cleanup took
// those, and 5.4 GiB used 2 hours earlier for the margin on top; every Go job after it compiled from nothing.
func TestTheMarginAboveTheReserveIsNotBuiltFromWarmBytes(t *testing.T) {
	// cumulative GiB idle >= 2h, 1d, 3d, 7d, 14d, 30d
	it := dirItem("go-build", "files", 98*GiB/10, 44*GiB/10, 0, 0, 0, 0)
	h := Headroom{MinFree: 25 * GiB, Keep: 25 * GiB, Hysteresis: 25 * GiB / 4}
	short := scan.Disk{Mount: "/", Size: 234 * GiB, Used: 2112 * GiB / 10, Free: 228 * GiB / 10}
	dp := Build(snap(short, it), headroomOpts(h)).Disks[0]
	if cut := EvictCutoffs(dp.Picked)[it.ID]; cut != 24*time.Hour {
		t.Errorf("cutoff %v, want 24h: files used 2 h ago must survive when a day's idle files reach the reserve", cut)
	}
	if !dp.Reachable || dp.Gap != 0 {
		t.Errorf("reachable %v gap %d: the reserve is reached, only the margin is smaller", dp.Reachable, dp.Gap)
	}

	// With too few idle bytes the reserve still wins: a full disk fails builds, a cold cache only slows them.
	fuller := scan.Disk{Mount: "/", Size: 234 * GiB, Used: 214 * GiB, Free: 20 * GiB}
	dp = Build(snap(fuller, it), headroomOpts(h)).Disks[0]
	if cut := EvictCutoffs(dp.Picked)[it.ID]; cut != 2*time.Hour {
		t.Errorf("cutoff %v, want 2h: 4.4 GiB idle for a day cannot bring 20 GiB free back to 25", cut)
	}
}

// Idle data further down the ranking still builds the margin after warm data was passed over.
func TestThePickGoesOnPastWarmItemsToIdleOnes(t *testing.T) {
	warm := item("warm", 8, 20) // weight 4 -> ranks above the image below
	warm.Kind = scan.KindDir
	warm.Path = "/c/warm"
	old := item("old", 5, 200)
	cands := []Candidate{{Item: warm, Reclaim: 8 * GiB, Score: 9}, {Item: old, Reclaim: 5 * GiB, Score: 1}}
	picked, got := PickKeepingWarm(cands, 4*GiB, 0, now)
	if len(picked) != 1 || picked[0].Item.Name != "old" || got != 5*GiB {
		t.Errorf("picked %s (%d bytes), want only the idle one", names(picked), got)
	}
}

func TestBucketPickIsCumulativeNotDoubleCounted(t *testing.T) {
	// 30d: 5, 14d: 10, 7d: 20, 3d: 30, 1d: 40, 2h: 50 (cumulative GiB)
	it := dirItem("go", "files", 50*GiB, 40*GiB, 30*GiB, 20*GiB, 10*GiB, 5*GiB)
	d := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 95 * GiB, Free: 5 * GiB}
	h := Headroom{MinFree: 10 * GiB, Keep: 10 * GiB, Hysteresis: 5 * GiB} // need 10 GiB
	dp := Build(snap(d, it), headroomOpts(h)).Disks[0]
	var sum int64
	for _, c := range dp.Picked {
		sum += c.Reclaim
	}
	// oldest first: 30d gives 5; 14d adds 5 more (10 cumulative) = need reached
	if dp.Reclaim != 10*GiB || sum != 10*GiB {
		t.Fatalf("reclaim %d, sum of picks %d, want exactly 10 GiB (a double count would pick fewer bytes)", dp.Reclaim, sum)
	}
	cut := EvictCutoffs(dp.Picked)[it.ID]
	if cut != 14*24*time.Hour {
		t.Errorf("executor cutoff %v, want 14d: the 7d unit idle 6d must survive", cut)
	}
	if len(dp.Commands) != 1 || !strings.Contains(dp.Commands[0], "-type f") || !strings.Contains(dp.Commands[0], "idle >= 14d") {
		t.Errorf("commands %v", dp.Commands)
	}
}

func TestPickingYoungerBucketTakesOlderOnesFirst(t *testing.T) {
	// the 3d bucket holds almost everything, the older ones almost nothing: rank may put 3d first
	it := dirItem("go", "children", 100*GiB, 90*GiB, 80*GiB, 2*GiB, 1*GiB, 1*GiB)
	cands := Expand(it, 2*time.Hour)
	Rank(cands, nil, now, nil)
	picked, got := Pick(cands, 70*GiB)
	if got != 80*GiB {
		t.Fatalf("got %d", got)
	}
	var seen []time.Duration
	for _, c := range picked {
		seen = append(seen, c.Cutoff)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] >= seen[i-1] {
			t.Errorf("older buckets must be taken before younger ones: %v", seen)
		}
	}
}

func TestPerUnitProtectRecent(t *testing.T) {
	it := dirItem("go", "files", 50*GiB, 40*GiB, 30*GiB, 20*GiB, 10*GiB, 5*GiB)
	// the item itself was written 10 minutes ago and is still eligible
	if why := ProtectReason(it, Options{ProtectRecent: 2 * time.Hour, Now: now}); why != "" {
		t.Errorf("hot evict item protected as a whole: %s", why)
	}
	for _, c := range Expand(it, 2*time.Hour) {
		if c.Cutoff < 2*time.Hour {
			t.Errorf("bucket %v younger than protect-recent", c.Cutoff)
		}
	}
	for _, c := range Expand(it, 24*time.Hour) {
		if c.Cutoff < 24*time.Hour {
			t.Errorf("protect-recent 24h still offered %v", c.Cutoff)
		}
	}
	whole := it
	whole.Evict = ""
	if why := ProtectReason(whole, Options{ProtectRecent: 2 * time.Hour, Now: now}); !strings.Contains(why, "protect-recent") {
		t.Errorf("a whole item written recently must stay protected: %q", why)
	}
}

func TestEvictItemWithoutBucketsIsProtected(t *testing.T) {
	it := dirItem("go", "files", 1, 1, 1, 1, 1, 1)
	it.Idle = nil
	if why := ProtectReason(it, Options{ProtectRecent: 2 * time.Hour, Now: now}); !strings.Contains(why, "idle ages") {
		t.Errorf("%q", why)
	}
}

func TestRankOrphansThenOverBudgetThenScore(t *testing.T) {
	mk := func(name, owner string, sizeGB int64, ageH int, dangling bool) Candidate {
		it := item(name, sizeGB, ageH)
		it.Owner, it.Dangling = owner, dangling
		return Candidate{Item: it, Reclaim: it.Size, Orphan: dangling}
	}
	cands := []Candidate{
		mk("big-old-fine", "ok", 50, 24*60, false),
		mk("small-over", "greedy", 1, 24, false),
		mk("tiny-orphan", "ok", 1, 1, true),
		mk("medium-fine", "ok", 10, 24*30, false),
	}
	Rank(cands, map[string]bool{"greedy": true}, now, nil)
	if got := names(cands); got != "tiny-orphan,small-over,big-old-fine,medium-fine" {
		t.Errorf("order %s", got)
	}
}

func TestRankScoreWeighsCostToRefill(t *testing.T) {
	img := item("an-image", 10, 24*10)
	proxy := scan.Item{ID: "dir:/p", Name: "proxy", Kind: scan.KindDir, Sub: "proxy", Owner: "ci", Path: "/p", Size: 10 * GB, LastUsed: img.LastUsed}
	cache := scan.Item{ID: "dir:/k", Name: "cache", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/k", Size: 10 * GB, LastUsed: img.LastUsed}
	checkout := scan.Item{ID: "dir:/h/builds/x", Name: "checkout", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/h/builds/x", Size: 10 * GB, LastUsed: img.LastUsed}
	var cands []Candidate
	for _, it := range []scan.Item{cache, proxy, img, checkout} {
		cands = append(cands, Candidate{Item: it, Reclaim: it.Size})
	}
	Rank(cands, nil, now, nil)
	if got := names(cands); got != "checkout,an-image,proxy,cache" {
		t.Errorf("same idle, same size: cheapest to refill goes first: %s", got)
	}
	over := func(c string) float64 {
		if c == "cache" {
			return 0.1
		}
		return config.DefaultWeights[c]
	}
	Rank(cands, nil, now, over)
	if names(cands)[:5] != "cache" {
		t.Errorf("config weight override ignored: %s", names(cands))
	}
}

func TestBuildKitWeightGrowsWithUsage(t *testing.T) {
	a := scan.Item{Kind: scan.KindBuildCache, UsageCount: 0}
	b := scan.Item{Kind: scan.KindBuildCache, UsageCount: 14}
	if wa, wb := weightOf(a, nil), weightOf(b, nil); wa != 4 || wb != 16 { // 4 x log2(2) and 4 x log2(16)
		t.Errorf("weights %v %v", wa, wb)
	}
}

func TestWhyNamesIdleSizeAndRefillCost(t *testing.T) {
	cands := []Candidate{{Item: item("old", 12, 24*9), Reclaim: 12 * GB}}
	Rank(cands, nil, now, nil)
	if w := cands[0].Why; !strings.Contains(w, "idle 9d") || !strings.Contains(w, "cheap to refill") {
		t.Errorf("why %q", w)
	}
}

func TestBucketsAreTakenOldestFirstEvenWhenAYoungerOneScoresHigher(t *testing.T) {
	// cumulative GiB: 30d 1, 14d 2, 7d 12. The 7d increment (10) alone would outscore the older ones.
	it := dirItem("go", "files", 12*GiB, 12*GiB, 12*GiB, 12*GiB, 2*GiB, 1*GiB)
	cands := Expand(it, 2*time.Hour)
	Rank(cands, nil, now, nil)
	if cands[0].Cutoff != 720*time.Hour || cands[1].Cutoff != 336*time.Hour {
		t.Fatalf("rank order %v then %v: oldest bucket first", cands[0].Cutoff, cands[1].Cutoff)
	}
	picked, got := Pick(cands, 2*GiB)
	if got != 2*GiB || EvictCutoffs(picked)[it.ID] != 336*time.Hour {
		t.Errorf("need 2 GiB: got %d with cutoff %v; the 7d bucket must not be touched", got, EvictCutoffs(picked)[it.ID])
	}
}

func TestHeadroomWithGuests(t *testing.T) {
	g := func(b int64) topo.GrowthInfo { return topo.GrowthInfo{Bytes: b, Note: "guest x may still grow"} }
	cases := []struct {
		name                       string
		minFree, burst, size       int64
		guest                      int64
		wantKeep, wantOwn, wantGst int64
	}{
		{"no guest: unchanged", 25 * GiB, 0, 234 * GiB, 0, 25 * GiB, 25 * GiB, 0},
		{"guest adds to min_free", 25 * GiB, 0, 234 * GiB, 34 * GiB, 59 * GiB, 25 * GiB, 34 * GiB},
		{"guest adds to the burst rule, not to a sum of both", 10 * GiB, 20 * GiB, 234 * GiB, 5 * GiB, 35 * GiB, 30 * GiB, 5 * GiB},
		{"capped at half the disk, guest share is what is left", 25 * GiB, 0, 100 * GiB, 80 * GiB, 50 * GiB, 25 * GiB, 25 * GiB},
		{"own share alone above the cap", 70 * GiB, 0, 100 * GiB, 10 * GiB, 50 * GiB, 50 * GiB, 0},
		{"negative growth is ignored", 25 * GiB, 0, 234 * GiB, -5 * GiB, 25 * GiB, 25 * GiB, 0},
	}
	for _, c := range cases {
		h := NewHeadroomWithGuests(c.minFree, c.burst, c.size, g(c.guest))
		if h.Keep != c.wantKeep || h.Own != c.wantOwn || h.Guest != c.wantGst {
			t.Errorf("%s: keep %d own %d guest %d GiB, want %d %d %d", c.name, h.Keep/GiB, h.Own/GiB, h.Guest/GiB, c.wantKeep/GiB, c.wantOwn/GiB, c.wantGst/GiB)
		}
	}
	// the hysteresis follows the bigger keep, so cleanup frees to Keep + Keep/4
	if h := NewHeadroomWithGuests(25*GiB, 0, 234*GiB, g(35*GiB)); h.Hysteresis != 15*GiB {
		t.Errorf("hysteresis %d GiB, want 15", h.Hysteresis/GiB)
	}
}

func TestHeadroomsWithOnlyChargesTheBackingMountAndHonoursTheSwitch(t *testing.T) {
	cfg := config.Default()
	disks := []scan.Disk{{Mount: "/", Size: 100 * GiB}, {Mount: "/srv/ci/data", Size: 234 * GiB}}
	growth := map[string]topo.GrowthInfo{"/srv/ci/data": {Bytes: 34 * GiB, Note: "guest g may still grow 34.0 GiB"}}
	if hs := HeadroomsWith(cfg, disks, growth); hs["/srv/ci/data"].Guest != 0 {
		t.Fatalf("default (guest_headroom unset) must not reserve the guests' growth: %+v", hs["/srv/ci/data"])
	}
	on := true
	cfg.GuestHeadroom = &on
	hs := HeadroomsWith(cfg, disks, growth)
	if hs["/"].Guest != 0 || hs["/srv/ci/data"].Guest != 34*GiB || hs["/srv/ci/data"].GuestNote == "" {
		t.Fatalf("%+v", hs)
	}
	off := false
	cfg.GuestHeadroom = &off
	if hs := HeadroomsWith(cfg, disks, growth); hs["/srv/ci/data"].Guest != 0 {
		t.Fatalf("guest_headroom: false still charged the guests: %+v", hs["/srv/ci/data"])
	}
	// a disk below its (guest-raised) keep needs freeing; the same disk would be fine without the guest term
	d := scan.Disk{Mount: "/srv/ci/data", Size: 234 * GiB, Free: 40 * GiB}
	if NeedBytes(d, &Headroom{Keep: 25 * GiB, Hysteresis: 5 * GiB}, 0) != 0 {
		t.Fatal("40 GiB free is above a 25 GiB keep")
	}
	cfgOn := config.Default()
	cfgOn.GuestHeadroom = &on
	with := HeadroomsWith(cfgOn, []scan.Disk{d}, growth)["/srv/ci/data"]
	if NeedBytes(d, &with, 0) <= 0 {
		t.Fatalf("40 GiB free is below a %d GiB keep and must need freeing", with.Keep/GiB)
	}
}

func TestGuestKeepMatchesHeadroom(t *testing.T) {
	const G = int64(1) << 30
	for _, c := range [][3]int64{{12 * G, G / 10, 97 * G}, {10 * G, 20 * G, 97 * G}, {25 * G, 4 * G, 234 * G}, {80 * G, 0, 100 * G}} {
		if got, want := topo.GuestKeep(c[0], c[1], c[2]), NewHeadroom(c[0], c[1], c[2]).Keep; got != want {
			t.Errorf("GuestKeep%v = %d, plan keep %d", c, got, want)
		}
	}
}

// A 12 GiB gradle home written 10 h ago and 0.3 GiB of Go files idle 3 d: the stale one goes first. With the
// old idle x size score the gradle home won (120 vs 21.6 GiB-hours) and the hot cache was emptied whole.
func TestScoreIsStalenessPerRefillCostNotSize(t *testing.T) {
	gradle := scan.Item{ID: "dir:/c/gradle", Name: "gradle-home", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/c/gradle",
		Mount: "/", Size: 12 * GiB, LastUsed: now.Add(-10 * time.Hour)}
	goFiles := dirItem("go-build", "files", 1*GiB, 1*GiB, 3*GiB/10, 0, 0, 0) // 0.3 GiB idle >= 3 d, nothing older
	d := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 99 * GiB, Free: 1 * GiB}
	h := Headroom{MinFree: 10 * GiB, Keep: 10 * GiB, Hysteresis: 5 * GiB}
	dp := Build(snap(d, gradle, goFiles), headroomOpts(h)).Disks[0]
	if len(dp.Picked) == 0 || dp.Picked[0].Item.Name != "go-build" {
		t.Fatalf("the cache idle 3 d must go before the one written 10 h ago, got %s", names(dp.Picked))
	}
	var gs, fs float64
	for _, c := range dp.Picked {
		if c.Item.Name == "gradle-home" {
			gs = c.Score
		} else if c.Item.Name == "go-build" && c.Cutoff == 72*time.Hour {
			fs = c.Score
		}
	}
	if gs == 0 || fs <= gs {
		t.Errorf("score gradle %.2f, go files %.2f: staleness per weight must put the files first", gs, fs)
	}
	// the same size must not change a score
	small := gradle
	small.Size = 1 * GiB
	a := Score(Candidate{Item: gradle, Reclaim: gradle.Size}, now, nil)
	b := Score(Candidate{Item: small, Reclaim: small.Size}, now, nil)
	if a != b {
		t.Errorf("score depends on size: %v vs %v", a, b)
	}
}

func TestOnlyEnforcedBudgetsPutAnOwnerFirst(t *testing.T) {
	big := item("big-owner", 10, 24)
	big.Owner = "ci-shared"
	older := item("older-owner", 10, 24*30)
	older.Owner = "team-b"
	for _, enforce := range []bool{false, true} {
		o := opts(50)
		o.Keep = nil
		o.RankBudgets = []config.Budget{{Owner: "ci-shared", Bytes: 1 * GB, Enforce: enforce}}
		dp := Build(snap(disk(90, 100), big, older), o).Disks[0]
		got := dp.Picked[0].Item.Name
		if enforce && got != "big-owner" {
			t.Errorf("enforced budget: the owner over it goes first, got %s", got)
		}
		if !enforce && got != "older-owner" {
			t.Errorf("an unenforced budget changed the order, got %s first", got)
		}
	}
}

// noatime: a hot read-only cache looks as old as its last write. Such a whole-mode item ranks after every item
// whose last use is known, however old its mtime is.
func TestUnknownLastUseRanksAfterKnownLastUse(t *testing.T) {
	mod := scan.Item{ID: "dir:/c/mod", Name: "go-mod", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/c/mod",
		Mount: "/", Size: 5 * GiB, LastUsed: now.Add(-60 * 24 * time.Hour), NoAtime: true}
	recent := scan.Item{ID: "dir:/c/npm", Name: "npm", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci", Path: "/c/npm",
		Mount: "/", Size: 5 * GiB, LastUsed: now.Add(-5 * time.Hour)}
	d := scan.Disk{Mount: "/", Size: 100 * GiB, Used: 95 * GiB, Free: 5 * GiB}
	h := Headroom{MinFree: 10 * GiB, Keep: 10 * GiB, Hysteresis: 5 * GiB}
	dp := Build(snap(d, mod, recent), headroomOpts(h)).Disks[0]
	if len(dp.Picked) < 1 || dp.Picked[0].Item.Name != "npm" {
		t.Fatalf("known last use first, got %s", names(dp.Picked))
	}
	all := dp.Picked
	if len(all) == 2 {
		if !strings.Contains(all[1].Why, "last use unknown (noatime)") {
			t.Errorf("the page must say why: %q", all[1].Why)
		}
	}
	mod.NoAtime = false // on an atime mount the 60-day-old one is the better victim
	dp = Build(snap(d, mod, recent), headroomOpts(h)).Disks[0]
	if dp.Picked[0].Item.Name != "go-mod" {
		t.Errorf("without noatime the old one goes first, got %s", names(dp.Picked))
	}
}
