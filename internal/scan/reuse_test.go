package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func din(mod func(*DecideInput)) DecideInput {
	in := DecideInput{Now: t0, Every: 6 * time.Hour, HasPrev: true, PrevMeasure: t0.Add(-7 * time.Hour),
		Pressure: 5, MaxPressure: 20}
	mod(&in)
	return in
}

func TestDecide(t *testing.T) {
	cases := []struct {
		name   string
		mod    func(*DecideInput)
		action Action
		reason string
	}{
		{"due, calm", func(*DecideInput) {}, Walk, ""},
		{"not due", func(i *DecideInput) { i.PrevMeasure = t0.Add(-5 * time.Hour) }, ReuseFresh, ""},
		{"due exactly at every", func(i *DecideInput) { i.PrevMeasure = t0.Add(-6 * time.Hour) }, Walk, ""},
		{"every unset walks every scan", func(i *DecideInput) { i.Every = 0; i.PrevMeasure = t0.Add(-time.Minute) }, Walk, ""},
		{"pressure over", func(i *DecideInput) { i.Pressure = 81 }, ReuseStale, "io pressure 81%"},
		{"pressure at threshold", func(i *DecideInput) { i.Pressure = 20 }, ReuseStale, "io pressure 20%"},
		{"pressure just under", func(i *DecideInput) { i.Pressure = 19.9 }, Walk, ""},
		{"pressure unknown", func(i *DecideInput) { i.Pressure = -1 }, Walk, ""},
		{"budget spent", func(i *DecideInput) { i.BudgetSpent = true }, ReuseStale, "walk budget spent"},
		{"not due beats pressure", func(i *DecideInput) { i.PrevMeasure = t0.Add(-time.Hour); i.Pressure = 90 }, ReuseFresh, ""},
		{"no previous: walks", func(i *DecideInput) { i.HasPrev = false }, Walk, ""},
		{"no previous, pressure: not measured", func(i *DecideInput) { i.HasPrev = false; i.Pressure = 81 }, NotMeasured, "not measured yet: io pressure 81%"},
		{"no previous, budget spent: not measured", func(i *DecideInput) { i.HasPrev = false; i.BudgetSpent = true }, NotMeasured, "not measured yet: walk budget spent"},
	}
	for _, c := range cases {
		got := Decide(din(c.mod))
		if got.Action != c.action || got.Reason != c.reason {
			t.Errorf("%s: got %+v, want action %d reason %q", c.name, got, c.action, c.reason)
		}
	}
}

const psi = "some avg10=94.00 avg60=90.12 avg300=60.33 total=123456789\nfull avg10=81.00 avg60=70.00 avg300=40.50 total=98765432\n"

func TestParsePSI(t *testing.T) {
	some, full, err := ParsePSI(psi)
	if err != nil || some != 94 || full != 81 {
		t.Fatalf("%v %v %v", some, full, err)
	}
	if _, _, err := ParsePSI("garbage"); err == nil {
		t.Fatal("garbage must fail")
	}
	if _, _, err := ParsePSI("some avg10=1.00 avg60=0 avg300=0 total=1\n"); err == nil {
		t.Fatal("missing full line must fail")
	}
}

func mkDir(t *testing.T, kb int) string {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "f"), make([]byte, kb*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

func runDirs(t *testing.T, cfg *config.Config, hist []*Snapshot, now time.Time, pressure float64) *Snapshot {
	t.Helper()
	snap := &Snapshot{Time: now}
	snap.Items = collectDirs(context.Background(), Options{Config: cfg, Now: now, History: hist,
		Pressure: func() (float64, bool) { return pressure, true }}, snap)
	return snap
}

func TestCollectDirsReuse(t *testing.T) {
	d := mkDir(t, 64)
	cfg := &config.Config{Caches: []config.Cache{{Name: "c", Path: d, Owner: "o", EveryDur: 6 * time.Hour}}}
	busy := runDirs(t, cfg, nil, t0, 99) // no previous, disk busy: not walked, size unknown
	if len(busy.Items) != 1 || !busy.Items[0].Unmeasured || busy.Items[0].Size != 0 || busy.Items[0].StaleReason != "not measured yet: io pressure 99%" {
		t.Fatalf("first scan under pressure must not walk: %+v", busy.Items)
	}
	first := runDirs(t, cfg, []*Snapshot{busy}, t0, 1) // an unmeasured item is no previous measurement
	if len(first.Items) != 1 || first.Items[0].Reused || first.Items[0].Unmeasured || first.Items[0].Size == 0 || !first.Items[0].MeasuredAt.Equal(t0) {
		t.Fatalf("first calm scan must walk: %+v", first.Items)
	}
	size := first.Items[0].Size
	os.WriteFile(filepath.Join(d, "g"), make([]byte, 256*1024), 0o644)

	second := runDirs(t, cfg, []*Snapshot{first}, t0.Add(3*time.Hour), 1)
	it := second.Items[0]
	if !it.Reused || it.Size != size || !it.MeasuredAt.Equal(t0) || it.StaleReason != "" {
		t.Fatalf("not due: want reuse of first measurement, got %+v", it)
	}
	third := runDirs(t, cfg, []*Snapshot{first, second}, t0.Add(7*time.Hour), 81)
	it = third.Items[0]
	if !it.Reused || it.Size != size || it.StaleReason != "io pressure 81%" || !it.MeasuredAt.Equal(t0) {
		t.Fatalf("due under pressure: want stale reuse, got %+v", it)
	}
	fourth := runDirs(t, cfg, []*Snapshot{first, second, third}, t0.Add(7*time.Hour), 2)
	it = fourth.Items[0]
	if it.Reused || it.Size <= size || !it.MeasuredAt.Equal(t0.Add(7*time.Hour)) {
		t.Fatalf("due and calm: want a fresh walk, got %+v", it)
	}
}

func TestCollectDirsBudgetSpent(t *testing.T) {
	d := mkDir(t, 8)
	cfg := &config.Config{Caches: []config.Cache{{Name: "c", Path: d, EveryDur: time.Hour}}}
	first := runDirs(t, cfg, nil, t0, 0)
	cfg.WalkBudget = "1ns"
	if n := runDirs(t, cfg, nil, t0, 0).Items[0]; !n.Unmeasured || n.StaleReason != "not measured yet: walk budget spent" {
		t.Fatalf("no previous, budget spent: %+v", n)
	}
	second := runDirs(t, cfg, []*Snapshot{first}, t0.Add(2*time.Hour), 0)
	if it := second.Items[0]; !it.Reused || it.StaleReason != "walk budget spent" {
		t.Fatalf("%+v", it)
	}
	if len(second.Warns) == 0 || !strings.Contains(second.Warns[0], "walk skipped") {
		t.Fatalf("warns %v", second.Warns)
	}
}

func TestWalkWithLimitsCutByBudget(t *testing.T) {
	st, cause, err := walkWithLimits(context.Background(), 50*time.Millisecond, nil, 20, time.Hour, blockUntilDone)
	if err != nil || cause != ErrBudgetSpent || !st.Cut {
		t.Fatalf("%+v %v %v", st, cause, err)
	}
}

func TestWalkWithLimitsCutByPressure(t *testing.T) {
	n := 0
	press := func() (float64, bool) { n++; return float64(n) * 15, true } // 15, 30: crosses 20 on the second read
	_, cause, _ := walkWithLimits(context.Background(), time.Minute, press, 20, 5*time.Millisecond, blockUntilDone)
	if cause != ErrIOPressure {
		t.Fatalf("%v", cause)
	}
}

func TestWalkWithLimitsNotCut(t *testing.T) {
	_, cause, _ := walkWithLimits(context.Background(), time.Minute, func() (float64, bool) { return 1, true }, 20, time.Millisecond,
		func(context.Context) (DirStat, error) { return DirStat{Size: 7}, nil })
	if cause != nil {
		t.Fatalf("%v", cause)
	}
}

func blockUntilDone(ctx context.Context) (DirStat, error) {
	<-ctx.Done()
	return DirStat{Size: 4096, Partial: true, Cut: true}, nil
}

// A walker that never returns on its own must not stall the scan or lose the snapshot.
func TestCollectDirsCutWalkStillFinishes(t *testing.T) {
	d := mkDir(t, 8)
	cfg := &config.Config{WalkBudget: "300ms", Caches: []config.Cache{{Name: "c", Path: d, EveryDur: time.Hour}}}
	snap := &Snapshot{Time: t0}
	start := time.Now()
	snap.Items = collectDirs(context.Background(), Options{Config: cfg, Now: t0,
		Pressure: func() (float64, bool) { return 1, true },
		Walker: func(ctx context.Context, _ string, _ int, _ string, _ time.Time) (DirStat, error) {
			return blockUntilDone(ctx)
		}}, snap)
	if el := time.Since(start); el > 300*time.Millisecond+time.Second {
		t.Fatalf("scan took %v, budget 300ms", el)
	}
	it := snap.Items[0]
	if !it.Partial || it.StaleReason != "walk cut: budget" || !it.MeasuredAt.Equal(t0) || it.Reused || !snap.Partial {
		t.Fatalf("%+v", it)
	}
	// next due time counts from the cut walk: not retried on the next scan
	next := &Snapshot{Time: t0.Add(15 * time.Minute)}
	next.Items = collectDirs(context.Background(), Options{Config: cfg, Now: next.Time, History: []*Snapshot{snap},
		Pressure: func() (float64, bool) { return 1, true },
		Walker: func(context.Context, string, int, string, time.Time) (DirStat, error) {
			t.Fatal("walked again")
			return DirStat{}, nil
		}}, next)
	if !next.Items[0].Reused || next.Items[0].Size != 4096 {
		t.Fatalf("%+v", next.Items[0])
	}
}

func TestOnlyDirsMeasuresJustThosePathsFreshOrReportsStale(t *testing.T) {
	a, b := mkDir(t, 64), mkDir(t, 64)
	cfg := &config.Config{Caches: []config.Cache{
		{Name: "a", Path: a, Owner: "o", EveryDur: 6 * time.Hour},
		{Name: "b", Path: b, Owner: "o", EveryDur: 6 * time.Hour},
	}}
	first := runDirs(t, cfg, nil, t0, 1)
	os.WriteFile(filepath.Join(a, "g"), make([]byte, 256*1024), 0o644)
	run := func(pressure float64) *Snapshot {
		snap := &Snapshot{Time: t0.Add(time.Hour)}
		snap.Items = collectDirs(context.Background(), Options{Config: cfg, Now: snap.Time, History: []*Snapshot{first},
			OnlyDirs: map[string]bool{a: true}, Pressure: func() (float64, bool) { return pressure, true }}, snap)
		return snap
	}
	calm := run(1)
	if len(calm.Items) != 1 || calm.Items[0].Path != a {
		t.Fatalf("only the picked directory may be looked at: %+v", calm.Items)
	}
	if calm.Items[0].Reused || calm.Items[0].Size <= first.Items[0].Size || !calm.Items[0].MeasuredAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("not due by every:, yet a re-check must walk now: %+v", calm.Items[0])
	}
	busy := run(81)
	if len(busy.Items) != 1 || !busy.Items[0].Reused || busy.Items[0].StaleReason != "io pressure 81%" {
		t.Fatalf("under pressure the re-check must report a stale size, not walk: %+v", busy.Items)
	}
	none := &Snapshot{Time: t0}
	none.Items = collectDirs(context.Background(), Options{Config: cfg, Now: t0, OnlyDirs: map[string]bool{}}, none)
	if len(none.Items) != 0 {
		t.Fatal("an empty OnlyDirs means no directory at all")
	}
}

func TestLastApplyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if ReadLastApply(dir) != nil {
		t.Fatal("none yet")
	}
	want := LastApply{Time: t0, Done: 2, Failed: 1, FreedBytes: 99, Actions: []string{"done: empty directory /x (1 B)"}}
	if err := WriteLastApply(dir, want); err != nil {
		t.Fatal(err)
	}
	got := ReadLastApply(dir)
	if got == nil || !got.Time.Equal(t0) || got.Done != 2 || got.Failed != 1 || got.FreedBytes != 99 || len(got.Actions) != 1 {
		t.Fatalf("%+v", got)
	}
	os.WriteFile(filepath.Join(dir, LastApplyFile), []byte("{not json"), 0o644)
	if ReadLastApply(dir) != nil {
		t.Fatal("an unreadable file must not break a scan")
	}
}

// ci-go-cache-* holds build/ (safe to evict by file) and mod/ (never by file): the broad
// glob excludes the whole go cache so only its own entries measure its parts.
func TestExcludedGlobMatchIsNotAnItem(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"gradle-home", "ci-go-cache-1/build", "ci-go-cache-1/mod"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
		os.WriteFile(filepath.Join(root, d, "f"), make([]byte, 8192), 0o644)
	}
	y := "caches:\n  - {name: ci, path: " + root + "/*, clean: true, exclude: '^ci-go-cache-'}\n  - {name: go-build, path: " + root + "/ci-go-cache-*/build, clean: true, evict: files}\n"
	p := filepath.Join(t.TempDir(), "l.yaml")
	os.WriteFile(p, []byte(y), 0o644)
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	snap := runDirs(t, cfg, nil, t0, 1)
	var got []string
	for _, it := range snap.Items {
		got = append(got, strings.TrimPrefix(it.Path, root))
	}
	if strings.Join(got, ",") != "/gradle-home,/ci-go-cache-1/build" {
		t.Fatalf("items %v", got)
	}
}

// A walk reused under `every:` must not keep reporting a path that was deleted since (a swap file, say).
func TestReusedWalkDropsAPathThatNoLongerExists(t *testing.T) {
	d := mkDir(t, 64)
	cfg := &config.Config{Caches: []config.Cache{{Name: "c", Path: d, Owner: "o", EveryDur: 6 * time.Hour}}}
	first := runDirs(t, cfg, nil, t0, 1)
	if len(first.Items) != 1 {
		t.Fatalf("%+v", first.Items)
	}
	second := runDirs(t, cfg, []*Snapshot{first}, t0.Add(time.Hour), 1)
	if len(second.Items) != 1 || !second.Items[0].Reused {
		t.Fatalf("path still there: want a reused item, got %+v", second.Items)
	}
	os.RemoveAll(d)
	third := runDirs(t, cfg, []*Snapshot{first, second}, t0.Add(2*time.Hour), 1)
	if len(third.Items) != 0 || len(third.Warns) != 0 {
		t.Fatalf("deleted path must be dropped without a size or a warning: %+v %v", third.Items, third.Warns)
	}
	stale := runDirs(t, cfg, []*Snapshot{first}, t0.Add(7*time.Hour), 99) // due, busy disk: would carry the old size
	if len(stale.Items) != 0 {
		t.Fatalf("stale reuse carried a deleted path: %+v", stale.Items)
	}
}
