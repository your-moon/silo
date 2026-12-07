package state

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func snapAt(daysAgo float64, items ...scan.Item) *scan.Snapshot {
	return &scan.Snapshot{Time: t0.Add(-time.Duration(daysAgo * 24 * float64(time.Hour))), Items: items,
		Disks: []scan.Disk{{Mount: "/", Used: 100}}}
}

func it(id string, size int64) scan.Item { return scan.Item{ID: id, Size: size} }

func TestStoreRoundTripOrdersByTime(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	for _, d := range []float64{1, 5, 3} {
		if err := s.Save(snapAt(d, it("a", 1))); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.Load(time.Time{})
	if err != nil || len(all) != 3 {
		t.Fatalf("%v %d", err, len(all))
	}
	if !all[0].Time.Before(all[1].Time) || !all[1].Time.Before(all[2].Time) {
		t.Error("not sorted oldest first")
	}
	cur, hist, err := s.Latest()
	if err != nil || len(hist) != 2 || !cur.Time.Equal(snapAt(1).Time) {
		t.Errorf("latest = %v hist=%d err=%v", cur.Time, len(hist), err)
	}
}

func TestLatestWithoutHistoryExplains(t *testing.T) {
	if _, _, err := (Store{Dir: t.TempDir()}).Latest(); err == nil {
		t.Fatal("want error")
	}
}

func TestGrowthVsPreviousAndWeek(t *testing.T) {
	cur := snapAt(0, it("team-b", 26_000), it("fresh", 500))
	hist := []*scan.Snapshot{
		snapAt(8, it("team-b", 6_400)),
		snapAt(7, it("team-b", 7_000)),
		snapAt(3, it("team-b", 15_000)),
		snapAt(0.5, it("team-b", 25_000)),
	}
	prev, week := Baselines(cur, hist)
	if prev != hist[3] || week != hist[1] {
		t.Fatalf("baselines: prev=%v week=%v", prev.Time, week.Time)
	}
	g := ItemGrowth(cur.Items[0], prev, week)
	if g.VsPrev.Delta != 1_000 || g.Vs7d.Delta != 19_000 || !g.VsPrev.Known || g.VsPrev.New {
		t.Errorf("team-b growth = %+v", g)
	}
	n := ItemGrowth(cur.Items[1], prev, week)
	if !n.VsPrev.New || n.VsPrev.Delta != 500 || !n.Vs7d.New {
		t.Errorf("new item growth = %+v", n)
	}
}

func TestGrowthShrinkAndMissingBaselines(t *testing.T) {
	cur := snapAt(0, it("a", 100))
	if g := ItemGrowth(cur.Items[0], nil, nil); g.VsPrev.Known || g.Vs7d.Known {
		t.Errorf("no history must be unknown: %+v", g)
	}
	prev, week := Baselines(cur, []*scan.Snapshot{snapAt(0.2, it("a", 300))})
	if week != nil {
		t.Error("a 5-hour-old scan must not serve as the 7-day baseline")
	}
	if g := ItemGrowth(cur.Items[0], prev, week); g.VsPrev.Delta != -200 {
		t.Errorf("shrink = %+v", g)
	}
}

func TestDiskDelta(t *testing.T) {
	cur := scan.Disk{Mount: "/", Used: 130}
	if d, ok := DiskDelta(cur, snapAt(1)); !ok || d != 30 {
		t.Errorf("delta = %d %v", d, ok)
	}
	if _, ok := DiskDelta(scan.Disk{Mount: "/other"}, snapAt(1)); ok {
		t.Error("unknown disk must not produce a delta")
	}
}

func TestSaveLeavesNoTempFilesAndKeepsPartialFlag(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	snap := snapAt(0, it("a", 1))
	snap.Partial, snap.SchemaVersion = true, scan.SchemaVersion
	if err := s.Save(snap); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(s.Dir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "scan-") || strings.HasSuffix(entries[0].Name(), ".tmp") {
		t.Fatalf("dir = %v", entries)
	}
	got, _ := s.Load(time.Time{})
	if len(got) != 1 || !got[0].Partial || got[0].SchemaVersion != 1 {
		t.Errorf("%+v", got)
	}
}

func TestLoadSkipsOldFilesAndRejectsNewerSchema(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.Save(snapAt(20, it("a", 1)))
	s.Save(snapAt(1, it("a", 1)))
	got, _ := s.Load(t0.Add(-10 * 24 * time.Hour))
	if len(got) != 1 {
		t.Errorf("window load = %d", len(got))
	}
	future := snapAt(0)
	future.SchemaVersion = 99
	s.Save(future)
	if _, err := s.Load(time.Time{}); err == nil {
		t.Error("a snapshot from a newer schema must be refused, not misread")
	}
}

func TestEachSkipsBadFileAndOrders(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	base := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	for _, h := range []int{3, 1, 2} {
		st.Save(&scan.Snapshot{SchemaVersion: 1, Time: base.Add(time.Duration(h) * time.Hour), Host: "h"})
	}
	os.WriteFile(filepath.Join(st.Dir, plainFor(base.Add(90*time.Minute))), []byte("{torn"), 0o644)
	var got []int
	skipped := st.Each(time.Time{}, func(s *scan.Snapshot) { got = append(got, s.Time.Hour()) })
	if len(skipped) != 1 || len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("got %v skipped %v", got, skipped)
	}
}

func TestGrowthIgnoresReusedPoints(t *testing.T) {
	m0 := t0.Add(-2 * time.Hour)
	base := snapAt(0.01, scan.Item{ID: "d", Size: 100, MeasuredAt: m0})
	reused := scan.Item{ID: "d", Size: 100, MeasuredAt: m0, Reused: true}
	if c := change(reused, base); c.Known {
		t.Fatalf("a reused value is not a new data point: %+v", c)
	}
	// base is itself a reuse of the same measurement, snapshot time differs
	base2 := snapAt(0.5, scan.Item{ID: "d", Size: 100, MeasuredAt: m0, Reused: true})
	if c := change(reused, base2); c.Known {
		t.Fatalf("%+v", c)
	}
	// reused value against an older, different measurement is real growth
	older := snapAt(2, scan.Item{ID: "d", Size: 60, MeasuredAt: t0.Add(-48 * time.Hour)})
	if c := change(reused, older); !c.Known || c.Delta != 40 {
		t.Fatalf("%+v", c)
	}
	// a fresh walk against a baseline is a data point
	fresh := scan.Item{ID: "d", Size: 130, MeasuredAt: t0}
	if c := change(fresh, base); !c.Known || c.Delta != 30 {
		t.Fatalf("%+v", c)
	}
	// snapshots from before measured_at existed fall back to the snapshot time
	if !SameMeasurement(scan.Item{Reused: true, MeasuredAt: t0}, scan.Item{}, t0) {
		t.Fatal("legacy baseline")
	}
}

func at(h float64) time.Time { return t0.Add(-time.Duration(h * float64(time.Hour))) }

// kept returns the ages (in hours) Retain keeps.
func kept(ages []float64, retention time.Duration) []float64 {
	var ts []time.Time
	for _, a := range ages {
		ts = append(ts, at(a))
	}
	var out []float64
	for i, k := range Retain(ts, t0, retention) {
		if k {
			out = append(out, ages[i])
		}
	}
	return out
}

func TestRetainTiers(t *testing.T) {
	day := 24.0
	// every 15 minutes for the raw window plus 2 days, then hourly-spaced probes into the daily tier
	rawH := int(RawWindow / time.Hour)
	var ages []float64
	for m := 0; m <= (rawH+48)*4; m++ {
		ages = append(ages, float64(m)*0.25)
	}
	got := kept(ages, DefaultRetention)
	var raw, hourly int
	hours := map[int]int{}
	for _, a := range got {
		switch {
		case a <= float64(rawH):
			raw++
		default:
			hourly++
			hours[int(a)]++
		}
	}
	if raw != rawH*4+1 {
		t.Errorf("raw tier kept %d, want %d (every scan of the raw window)", raw, rawH*4+1)
	}
	for h, n := range hours {
		if n != 1 {
			t.Errorf("hour %d kept %d snapshots, want 1", h, n)
		}
	}
	if hourly != 48 {
		t.Errorf("hourly tier kept %d, want 48 (the 48 hours past the raw window)", hourly)
	}
	// daily tier and retention: hourly data from 15 d to 95 d old
	ages = nil
	for h := 15 * 24; h <= 95*24; h++ {
		ages = append(ages, float64(h))
	}
	got = kept(ages, DefaultRetention)
	days := map[int]bool{}
	for _, a := range got {
		if a > 90*day {
			t.Errorf("age %.0f h kept past retention", a)
		}
		d := int(at(a).Unix() / 86400)
		if days[d] {
			t.Errorf("day %d kept twice", d)
		}
		days[d] = true
	}
	if len(got) < 74 || len(got) > 77 {
		t.Errorf("daily tier kept %d, want about 76 days", len(got))
	}
}

func apply(ts []time.Time, now time.Time) []time.Time {
	var left []time.Time
	for i, k := range Retain(ts, now, DefaultRetention) {
		if k {
			left = append(left, ts[i])
		}
	}
	return left
}

// Compacting every few hours as time passes must leave what compacting once at the end would:
// an agent that runs every 15 minutes and one that was off for a week agree.
func TestRetainStepwiseEqualsOneShot(t *testing.T) {
	var all []time.Time
	for m := 0; m < 100*24*6; m++ {
		all = append(all, t0.Add(-time.Duration(m)*10*time.Minute))
	}
	end := t0.Add(10 * 24 * time.Hour)
	once := apply(all, end)
	step := all
	for now := t0; !now.After(end); now = now.Add(7 * time.Hour) {
		step = apply(step, now)
	}
	step = apply(step, end)
	// The only place the two may differ is the day that straddles the 90-day edge (its earliest file expires
	// while a later one was already thinned away), so compare what is clearly inside retention.
	inside := func(ts []time.Time) (out []time.Time) {
		for _, x := range ts {
			if end.Sub(x) < 88*24*time.Hour {
				out = append(out, x)
			}
		}
		return
	}
	once, step = inside(once), inside(step)
	if len(once) != len(step) {
		t.Fatalf("one-shot kept %d, stepwise %d", len(once), len(step))
	}
	for i := range once {
		if !once[i].Equal(step[i]) {
			t.Fatalf("differ at %d: %v vs %v", i, once[i], step[i])
		}
	}
	if again := apply(once, end); len(again) != len(once) {
		t.Errorf("a second pass at the same time dropped %d", len(once)-len(again))
	}
}

func TestCompactGzipsPlainFilesAndKeepsNewest(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	// an old plain store: one snapshot every 20 minutes for the raw window plus 3 days
	rawH := int(RawWindow / time.Hour)
	var n int
	for m := 0; m < (rawH+72)*3; m++ {
		snap := &scan.Snapshot{SchemaVersion: 1, Time: t0.Add(-time.Duration(m) * 20 * time.Minute), Host: "h", Disks: []scan.Disk{{Mount: "/", Used: int64(m)}}}
		b, _ := json.Marshal(snap)
		if err := os.WriteFile(filepath.Join(st.Dir, plainFor(snap.Time)), b, 0o644); err != nil {
			t.Fatal(err)
		}
		n++
	}
	res := st.Compact(t0, DefaultRetention)
	if len(res.Failed) != 0 {
		t.Fatal(res.Failed)
	}
	ents, _ := os.ReadDir(st.Dir)
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json.gz") {
			t.Fatalf("leftover %s", e.Name())
		}
	}
	// the raw window at 3 scans an hour + 1, then 72 hourly
	want := rawH*3 + 1 + 72
	if len(ents) != want || res.Removed != n-want {
		t.Errorf("%d files, removed %d; want %d files, removed %d", len(ents), res.Removed, want, n-want)
	}
	if cur, _, err := st.Latest(); err != nil || !cur.Time.Equal(t0) || cur.Disks[0].Used != 0 {
		t.Errorf("latest after compaction: %v %v", cur, err)
	}
	again := st.Compact(t0, DefaultRetention)
	if again.Removed != 0 || again.Gzipped != 0 {
		t.Errorf("second pass changed things: %+v", again)
	}
}

func TestCompactNeverLosesAFileItCannotGzip(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	snap := &scan.Snapshot{SchemaVersion: 1, Time: t0, Host: "h"}
	b, _ := json.Marshal(snap)
	os.WriteFile(filepath.Join(st.Dir, plainFor(t0)), b, 0o644)
	// the gzipped name is taken by a directory: writing the copy fails
	if err := os.Mkdir(filepath.Join(st.Dir, fileFor(t0)), 0o755); err != nil {
		t.Fatal(err)
	}
	res := st.Compact(t0, DefaultRetention)
	if len(res.Failed) == 0 {
		t.Fatal("want the failure reported")
	}
	got, err := os.ReadFile(filepath.Join(st.Dir, plainFor(t0)))
	if err != nil || !bytes.Equal(got, b) {
		t.Fatalf("original lost: %v", err)
	}
	// a damaged plain file is carried over, not parsed, not dropped
	st2 := Store{Dir: t.TempDir()}
	os.WriteFile(filepath.Join(st2.Dir, plainFor(t0)), []byte("{torn"), 0o644)
	if r := st2.Compact(t0, DefaultRetention); len(r.Failed) != 0 || r.Gzipped != 1 {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(st2.Dir, fileFor(t0))); err != nil {
		t.Error("damaged snapshot not carried over")
	}
}

func TestReadsPlainAndGzipAndOutOfOrderSaveKeepsLatest(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	plain := &scan.Snapshot{SchemaVersion: 1, Time: at(3), Host: "h"}
	b, _ := json.Marshal(plain)
	os.WriteFile(filepath.Join(st.Dir, plainFor(plain.Time)), b, 0o644)
	st.Save(&scan.Snapshot{SchemaVersion: 1, Time: at(1), Host: "h"})
	st.Save(&scan.Snapshot{SchemaVersion: 1, Time: at(2), Host: "h"}) // arrives after the newer one
	all, err := st.Load(time.Time{})
	if err != nil || len(all) != 3 || !all[0].Time.Equal(at(3)) || !all[2].Time.Equal(at(1)) {
		t.Fatalf("%v %d", err, len(all))
	}
	if got := st.Newest(); !got.Equal(at(1)) {
		t.Errorf("newest = %v after an older snapshot arrived late", got)
	}
	// saving a scan twice leaves one file
	st.Save(&scan.Snapshot{SchemaVersion: 1, Time: at(3), Host: "h"})
	if n := len(st.Times()); n != 3 {
		t.Errorf("%d snapshots after a re-save", n)
	}
	if ents, _ := os.ReadDir(st.Dir); len(ents) != 3 {
		t.Errorf("%d files after a re-save", len(ents))
	}
}

func TestRetainKeepsTheEarliestOfEachBucket(t *testing.T) {
	// three scans in one hour just past the raw window, three in one day three weeks back
	h := RawWindow + 12*time.Hour
	ts := []time.Time{
		t0.Add(-h + 40*time.Minute), t0.Add(-h), t0.Add(-h + 20*time.Minute),
		t0.Add(-21*24*time.Hour + 5*time.Hour), t0.Add(-21*24*time.Hour + 1*time.Hour), t0.Add(-21*24*time.Hour + 9*time.Hour),
	}
	keep := Retain(ts, t0, DefaultRetention)
	want := []bool{false, true, false, false, true, false}
	for i := range want {
		if keep[i] != want[i] {
			t.Errorf("keep = %v, want %v: the earliest of an hour or day stays, so a kept file stays kept", keep, want)
			break
		}
	}
}

func TestCompactKeepsTheNewestEvenWhenItIsPastRetention(t *testing.T) {
	st := Store{Dir: t.TempDir()}
	for _, d := range []int{200, 150, 120} {
		st.Save(&scan.Snapshot{SchemaVersion: 1, Time: t0.Add(-time.Duration(d) * 24 * time.Hour), Host: "h"})
	}
	res := st.Compact(t0, DefaultRetention)
	if res.Removed != 2 || len(st.Times()) != 1 || !st.Newest().Equal(t0.Add(-120*24*time.Hour)) {
		t.Fatalf("%+v %v", res, st.Times())
	}
}
