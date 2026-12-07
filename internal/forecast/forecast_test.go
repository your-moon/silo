package forecast

import (
	"math"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func linear(n int, step time.Duration, start, perDay int64) []Point {
	var pts []Point
	for i := 0; i < n; i++ {
		t := now.Add(-time.Duration(n-1-i) * step)
		pts = append(pts, Point{t, start + int64(float64(perDay)*t.Sub(now.Add(-time.Duration(n-1)*step)).Hours()/24)})
	}
	return pts
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestRateLinear(t *testing.T) {
	for _, perDay := range []int64{-5 << 30, 0, 1 << 30, 7 << 30} {
		pts := linear(96, 15*time.Minute, 50<<30, perDay)
		r, _, ok := Rate(pts, now, Day)
		if !ok || !near(r, float64(perDay), math.Abs(float64(perDay))*0.01+1e6) {
			t.Errorf("perDay %d: got %v ok=%v", perDay, r, ok)
		}
	}
}

func TestRateUsesAllPointsNotEnds(t *testing.T) {
	// a spike on the last point must not dominate: the median piece ignores it, first/last would not
	ramp := linear(50, 30*time.Minute, 1000, 1000)
	ramp[49].V += 100000
	fit, _, ok := Rate(ramp, now, Day)
	ends := float64(ramp[49].V-ramp[0].V) / (ramp[49].T.Sub(ramp[0].T).Hours() / 24)
	if !ok || !(fit < ends/10) {
		t.Errorf("fit %v should be far below first/last %v", fit, ends)
	}
}

func TestRateWindow(t *testing.T) {
	old := linear(10, time.Hour, 0, 100<<30) // old fast growth, 10h long
	for i := range old {
		old[i].T = old[i].T.Add(-3 * Day)
	}
	recent := []Point{{now.Add(-2 * time.Hour), 500}, {now.Add(-1 * time.Hour), 500}, {now, 500}}
	r24, _, _ := Rate(append(old, recent...), now, Day)
	if r24 != 0 {
		t.Errorf("24h window leaked old points: %v", r24)
	}
	_, n7, _ := Rate(append(old, recent...), now, 7*Day)
	if n7 != 13 {
		t.Errorf("7d window scans = %d", n7)
	}
}

func TestRateNeedsTwoPoints(t *testing.T) {
	if _, _, ok := Rate([]Point{{now, 1}}, now, Day); ok {
		t.Fatal("one point gave a rate")
	}
	if _, _, ok := Rate([]Point{{now, 1}, {now, 2}}, now, Day); ok {
		t.Fatal("zero time spread gave a rate")
	}
}

func TestDaysUntilFull(t *testing.T) {
	cases := []struct {
		name  string
		free  int64
		rate  float64
		scans int
		want  float64
		ok    bool
	}{
		{"ten days", 100 << 30, float64(10 << 30), 5, 10, true},
		{"half day", 5 << 30, float64(10 << 30), 3, 0.5, true},
		{"shrinking", 100 << 30, -1, 50, 0, false},
		{"flat", 100 << 30, 0, 50, 0, false},
		{"two scans", 100 << 30, float64(1 << 30), 2, 0, false},
		{"full", 0, float64(1 << 30), 9, 0, true},
	}
	for _, c := range cases {
		d, ok := DaysUntilFull(c.free, c.rate, c.scans)
		if ok != c.ok || (ok && !near(d, c.want, 1e-9)) {
			t.Errorf("%s: got %v %v want %v %v", c.name, d, ok, c.want, c.ok)
		}
	}
}

func TestForecastEndToEnd(t *testing.T) {
	pts := linear(7*24, time.Hour, 10<<30, 2<<30)
	r := Forecast(pts, 20<<30, now)
	if !r.HasDaysFull || !near(r.DaysFull, 10, 0.3) {
		t.Fatalf("days full %v %v", r.DaysFull, r.HasDaysFull)
	}
	if !r.Has24h || !near(r.Rate24h, float64(2<<30), 1e7) {
		t.Fatalf("24h %v", r.Rate24h)
	}
}

func TestRateNeedsHistorySpanningAQuarterOfTheWindow(t *testing.T) {
	now := time.Date(2026, 12, 5, 17, 18, 0, 0, time.UTC)
	short := []Point{{now.Add(-22 * time.Minute), 100 << 30}, {now.Add(-8 * time.Minute), 103 << 30}, {now, 100 << 30}}
	if _, _, ok := Rate(short, now, Day); ok {
		t.Error("24h rate from 22 minutes of history")
	}
	long := linear(25, 30*time.Minute, 100<<30, 8<<30) // 12 h of scans every 30 min, +8 GiB/day
	if r, _, ok := Rate(long, now, Day); !ok || r < 7.9*(1<<30) || r > 8.1*(1<<30) {
		t.Errorf("24h rate over 12h = %v %v, want ~8 GiB/day", r, ok)
	}
	if _, _, ok := Rate(long, now, 7*Day); ok {
		t.Error("7d rate from 12 hours of history")
	}
}

func TestBurst(t *testing.T) {
	m := func(n int) time.Time { return now.Add(-time.Duration(n) * time.Minute) }
	gib := int64(1 << 30)
	cases := []struct {
		name string
		pts  []Point
		want int64
	}{
		{"no history", nil, 0},
		{"one point", []Point{{m(10), 5 * gib}}, 0},
		{"falling only", []Point{{m(60), 9 * gib}, {m(45), 5 * gib}, {m(30), 1 * gib}}, 0},
		{"adjacent rise", []Point{{m(60), 10 * gib}, {m(45), 13 * gib}}, 3 * gib},
		{"rise across two scans 30 min apart counts", []Point{{m(60), 10 * gib}, {m(45), 12 * gib}, {m(30), 16 * gib}}, 6 * gib},
		{"rise across 45 min does not count", []Point{{m(60), 10 * gib}, {m(15), 20 * gib}}, 0},
		{"exactly 30 min counts", []Point{{m(40), 10 * gib}, {m(10), 20 * gib}}, 10 * gib},
		{"largest of several", []Point{{m(300), 1 * gib}, {m(290), 2 * gib}, {m(100), 5 * gib}, {m(90), 12 * gib}}, 7 * gib},
		{"unsorted input", []Point{{m(45), 13 * gib}, {m(60), 10 * gib}}, 3 * gib},
		{"older than 7d ignored", []Point{{now.Add(-8 * Day), 1 * gib}, {now.Add(-8*Day + 10*time.Minute), 50 * gib}}, 0},
	}
	for _, c := range cases {
		if got := Burst(c.pts, now, BurstWindow, BurstGap); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

// The burst sizes every disk's reserve; a week catches a weekly peak (release day).
// The snapshot store keeps every scan for this window (state.RawWindow).
func TestBurstWindowIsAWeek(t *testing.T) {
	if BurstWindow != 7*Day {
		t.Fatalf("BurstWindow = %v, want 7 days", BurstWindow)
	}
}

// Disk used grows a little, one cleanup frees ~100 GiB mid-window, and the least-squares line through it says
// -100.6 GiB/day. One cleanup must not decide the rate.
func TestOneCleanupDoesNotDecideTheRate(t *testing.T) {
	gib := int64(1 << 30)
	var pts []Point
	used := 60 * gib
	for i := 0; i < 49; i++ { // 12 h, scan every 15 min, +0.25 GiB each = +24 GiB/day
		t := now.Add(-time.Duration(48-i) * 15 * time.Minute)
		used += gib / 4
		if i == 24 {
			used -= 100 * gib // the cleanup
		}
		pts = append(pts, Point{t, used})
	}
	r, _, ok := Rate(pts, now, Day)
	if !ok || !near(r, float64(24*gib), float64(gib)) {
		t.Fatalf("rate %.1f GiB/day (ok=%v), want about +24 around one cleanup", r/float64(gib), ok)
	}
	// and a flat disk with only a cleanup is flat, not shrinking by the size of the cleanup
	flat := []Point{}
	used = 100 * gib
	for i := 0; i < 49; i++ {
		if i == 30 {
			used -= 50 * gib
		}
		flat = append(flat, Point{now.Add(-time.Duration(48-i) * 15 * time.Minute), used})
	}
	if r, _, ok := Rate(flat, now, Day); !ok || r != 0 {
		t.Errorf("flat disk with one cleanup: rate %v ok=%v, want 0", r, ok)
	}
}

func TestNotEnoughHistoryUnderTwelveHours(t *testing.T) {
	short := linear(45, 15*time.Minute, 100<<30, 8<<30) // 11 h
	if _, _, ok := Rate(short, now, Day); ok {
		t.Error("a rate from 11 hours of history")
	}
	ok12 := linear(49, 15*time.Minute, 100<<30, 8<<30) // 12 h
	if _, _, ok := Rate(ok12, now, Day); !ok {
		t.Error("no rate from exactly 12 hours")
	}
}
