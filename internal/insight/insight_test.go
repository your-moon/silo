package insight

import (
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func snapAt(age time.Duration, used int64, ownerGB int64) *scan.Snapshot {
	return snapAtBytes(age, used<<30, ownerGB<<30)
}

func snapAtBytes(age time.Duration, used, ownerBytes int64) *scan.Snapshot {
	return &scan.Snapshot{SchemaVersion: 1, Host: "h", Time: now.Add(-age),
		Disks: []scan.Disk{{Mount: "/", Size: 100 << 30, Used: used, Free: (100 << 30) - used}},
		Items: []scan.Item{{ID: "a", Name: "a", Owner: "team-b", Size: ownerBytes, Mount: "/", Kind: scan.KindDir, Path: "/a"}}}
}

func TestLoadStreamsForecastOwnersAndBaselines(t *testing.T) {
	st := state.Store{Dir: t.TempDir()}
	// 8 days, one scan every 6h; disk +1 GiB/day from 40, team-b 10 GiB +1/day
	for h := 8 * 24; h >= 0; h -= 6 {
		d := float64(8*24-h) / 24 // growth is smooth: a real rate is a median over 2 h pieces, not a staircase
		if err := st.Save(snapAtBytes(time.Duration(h)*time.Hour, int64((40+d)*(1<<30)), int64((10+d)*(1<<30)))); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Budgets = []config.Budget{{Owner: "team-b", Bytes: 15 << 30, Enforce: true}}
	h, err := Load(st, cfg, now, 80)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Disks[0].F.HasDaysFull || h.Disks[0].F.DaysFull < 40 || h.Disks[0].F.DaysFull > 70 {
		t.Fatalf("days full %+v", h.Disks[0].F)
	}
	o := h.Owners[0]
	if o.Owner != "team-b" || o.Over < 2<<30+1<<29 || o.Over > 3<<30+1<<29 || !o.HasRate {
		t.Fatalf("%+v", o)
	}
	if h.Prev == nil || !h.Prev.Time.Equal(now.Add(-6*time.Hour)) {
		t.Fatalf("prev %v", h.Prev)
	}
	if h.Week == nil || h.Week.Time.Sub(now.Add(-7*24*time.Hour)) != 0 {
		t.Fatalf("week %v", h.Week)
	}
	var budgetAlert bool
	for _, a := range h.Alerts {
		budgetAlert = budgetAlert || a.Key == "h/budget:team-b"
	}
	if !budgetAlert {
		t.Fatalf("alerts %v", h.Alerts)
	}
}

func TestLoadEmptyStore(t *testing.T) {
	if _, err := Load(state.Store{Dir: t.TempDir()}, config.Default(), now, 80); err == nil {
		t.Fatal("empty store must error")
	}
}

func TestLoadedAppendMatchesRead(t *testing.T) {
	st := state.Store{Dir: t.TempDir()}
	for h := 8 * 24; h >= 1; h -= 6 {
		d := float64(8*24-h) / 24
		if err := st.Save(snapAtBytes(time.Duration(h)*time.Hour, int64((40+d)*(1<<30)), int64((10+d)*(1<<30)))); err != nil {
			t.Fatal(err)
		}
	}
	base, err := Read(st)
	if err != nil {
		t.Fatal(err)
	}
	nextSnap := snapAtBytes(0, 49<<30, 19<<30)
	if err := st.Save(nextSnap); err != nil {
		t.Fatal(err)
	}
	inc, ok := base.Append(nextSnap, st.Newest())
	if !ok {
		t.Fatal("Append returned false for live newer snapshot")
	}
	full, err := Read(st)
	if err != nil {
		t.Fatal(err)
	}
	if !inc.Newest.Equal(full.Newest) || !inc.Cur.Time.Equal(full.Cur.Time) || !inc.Prev.Time.Equal(full.Prev.Time) {
		t.Fatalf("timestamps mismatch: inc=(%v,%v,%v) full=(%v,%v,%v)", inc.Newest, inc.Cur.Time, inc.Prev.Time, full.Newest, full.Cur.Time, full.Prev.Time)
	}
	if len(inc.DiskPts["/"]) != len(full.DiskPts["/"]) || len(inc.OwnerPts["team-b"]) != len(full.OwnerPts["team-b"]) {
		t.Fatalf("series len mismatch: inc=(%d,%d) full=(%d,%d)", len(inc.DiskPts["/"]), len(inc.OwnerPts["team-b"]), len(full.DiskPts["/"]), len(full.OwnerPts["team-b"]))
	}
	// Replayed or out-of-order snapshots must fall back to Read.
	replayed := *nextSnap
	replayed.Time = nextSnap.Time.Add(time.Minute)
	replayed.Replayed = true
	if _, ok := inc.Append(&replayed, replayed.Time); ok {
		t.Error("Append must refuse replayed snapshots")
	}
}
