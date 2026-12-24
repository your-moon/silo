package report

import (
	"testing"
	"time"

	"github.com/your-moon/silo/internal/forecast"
)

func TestMeterMarksTheReserveAndTheDiskBelowIt(t *testing.T) {
	m := newMeter(70, 30, 20, true)
	if m.Used != 70 || m.Keep != 20 || m.Below {
		t.Errorf("30 free of 100 with 20 in reserve: %+v", m)
	}
	if m = newMeter(85, 15, 20, true); !m.Below {
		t.Errorf("15 free with 20 in reserve is below it: %+v", m)
	}
	if m = newMeter(85, 15, 0, false); m.Below || m.Keep != 0 {
		t.Errorf("no reserve known: %+v", m)
	}
	if m = newMeter(0, 0, 0, false); m.Used != 0 {
		t.Errorf("empty disk: %+v", m)
	}
}

func TestChartKeepsShortSpikesAndSaysNothingWithoutHistory(t *testing.T) {
	var pts []forecast.Point
	for i := 0; i < 960; i++ { // ten days, every 15 minutes
		pts = append(pts, forecast.Point{T: now.Add(-time.Duration(959-i) * 15 * time.Minute), V: 500})
	}
	pts[401].V = 900 // one scan long
	got := thin(pts, pts[0].T, pts[959].T.Sub(pts[0].T))
	if len(got) > 2*chartBuckets+2 {
		t.Errorf("%d points left", len(got))
	}
	peak := int64(0)
	for i, p := range got {
		peak = max(peak, p.V)
		if i > 0 && p.T.Before(got[i-1].T) {
			t.Fatal("points out of order")
		}
	}
	if peak != 900 {
		t.Errorf("the spike was thinned away: peak %d", peak)
	}
	c := newChart(pts, 500, 500, 200, true)
	if c == nil || !c.HasLimit || c.Below {
		t.Fatalf("%+v", c)
	}
	// the axis runs from 45% (5 points under the lowest value, to the ten below: 40%) to 100%, the reserve starts at 80%
	if c.LimitY < 39.9 || c.LimitY > 40.1 {
		t.Errorf("reserve line at %.1f of 120, want 40", c.LimitY)
	}
	if newChart(pts[:2], 500, 500, 0, false) != nil || newChart(pts[:4], 500, 500, 0, false) != nil {
		t.Error("two scans, or 45 minutes, are not a history")
	}
}

func TestSplitNote(t *testing.T) {
	for in, want := range map[string][2]string{
		"4.7 GiB":                                 {"4.7 GiB", ""},
		"4.7 GiB as of 1h ago (io pressure 28%)":  {"4.7 GiB", "as of 1h ago (io pressure 28%)"},
		">=41.3 GiB (walk cut: io pressure)":      {">=41.3 GiB", "walk cut: io pressure"},
		"in use (mounted by a running container)": {"in use (mounted by a running container)", ""},
		"12h (last use unknown: noatime, x)":      {"12h", "last use unknown: noatime, x"},
	} {
		if v, n := splitNote(in); v != want[0] || n != want[1] {
			t.Errorf("%q: %q, %q", in, v, n)
		}
	}
}
