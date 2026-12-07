// Package forecast turns a series of (time, bytes) points into a growth rate
// and a days-until-full estimate. Pure functions, no I/O.
package forecast

import (
	"math"
	"sort"
	"time"
)

type Point struct {
	T time.Time
	V int64
}

const Day = 24 * time.Hour

// MinScans is how many scans a window needs before a rate is trusted for
// days-until-full.
const MinScans = 3

// MinSpanDivisor: a window's rate needs history spanning window/MinSpanDivisor.
const MinSpanDivisor = 4

// MinSpan is the least history any rate needs, whatever the window. Under it the page says "not enough
// history": a day's rate read off a few hours is a guess (it said -100.6 GiB/day off one cleanup).
const MinSpan = 12 * time.Hour

// BinWidth is the length of the pieces a rate is made of.
const BinWidth = 2 * time.Hour

// Rate is the robust growth rate in bytes per day over the points inside (now-window, now]: the points are cut
// into 2-hour pieces, each piece gives its net change per second, and the rate is the MEDIAN piece scaled to a
// day. One cleanup that frees 100 GiB spoils one piece in a dozen and the median ignores it; a least-squares
// line through the same points said the disk was shrinking by 100 GiB a day. ok is false with fewer than two
// points, fewer than three usable pieces, or points spanning less than MinSpan or window/MinSpanDivisor.
func Rate(pts []Point, now time.Time, window time.Duration) (perDay float64, n int, ok bool) {
	from := now.Add(-window)
	var in []Point
	for _, p := range pts {
		if p.T.After(now) || !p.T.After(from) {
			continue
		}
		in = append(in, p)
	}
	sort.SliceStable(in, func(i, j int) bool { return in[i].T.Before(in[j].T) })
	n = len(in)
	if n < 2 {
		return 0, n, false
	}
	t0 := in[0].T
	span := in[n-1].T.Sub(t0)
	if span < MinSpan || span < window/MinSpanDivisor {
		return 0, n, false
	}
	type piece struct{ dv, dt float64 }
	bins := map[int]*piece{}
	for i := 1; i < n; i++ {
		dt := in[i].T.Sub(in[i-1].T)
		if dt <= 0 {
			continue
		}
		k := int(in[i-1].T.Sub(t0) / BinWidth)
		b := bins[k]
		if b == nil {
			b = &piece{}
			bins[k] = b
		}
		b.dv += float64(in[i].V - in[i-1].V)
		b.dt += dt.Seconds()
	}
	var rates []float64
	for _, b := range bins {
		if b.dt >= BinWidth.Seconds()/2 { // a sliver at the end of the window is not a measurement
			rates = append(rates, b.dv/b.dt)
		}
	}
	if len(rates) < 3 {
		return 0, n, false
	}
	sort.Float64s(rates)
	m := rates[len(rates)/2]
	if len(rates)%2 == 0 {
		m = (rates[len(rates)/2-1] + rates[len(rates)/2]) / 2
	}
	return m * Day.Seconds(), n, true
}

// DaysUntilFull is free/rate. ok is false when the disk is not growing or
// fewer than MinScans scans back the rate.
func DaysUntilFull(free int64, perDay float64, scans int) (float64, bool) {
	if scans < MinScans || perDay <= 0 || math.IsNaN(perDay) || free < 0 {
		return 0, false
	}
	return float64(free) / perDay, true
}

type Result struct {
	Rate24h, Rate7d float64
	Has24h, Has7d   bool
	Scans7d         int
	DaysFull        float64
	HasDaysFull     bool
}

// Forecast reports growth over 24 h and 7 d and days until `free` bytes run out at the 7 d rate.
func Forecast(pts []Point, free int64, now time.Time) Result {
	var r Result
	r.Rate24h, _, r.Has24h = Rate(pts, now, Day)
	r.Rate7d, r.Scans7d, r.Has7d = Rate(pts, now, 7*Day)
	if r.Has7d {
		r.DaysFull, r.HasDaysFull = DaysUntilFull(free, r.Rate7d, r.Scans7d)
	}
	return r
}

// BurstWindow and BurstGap define the burst: the largest rise of used bytes
// between two scans at most BurstGap apart, looked for in the last BurstWindow.
// The window is the raw tier of the snapshot store (state.RawWindow): older
// history is thinned to one scan per hour, which has no pair 30 minutes apart.
// It is a week so a weekly peak (a release day) still sizes the reserve.
const (
	BurstWindow = 7 * Day
	BurstGap    = 30 * time.Minute
)

// Burst is the largest rise of V between any two points at most maxGap apart
// (the earlier one first) inside (now-window, now]. Points may come in any
// order. No pair, or no rise, gives 0.
func Burst(pts []Point, now time.Time, window, maxGap time.Duration) int64 {
	from := now.Add(-window)
	var in []Point
	for _, p := range pts {
		if p.T.After(now) || !p.T.After(from) {
			continue
		}
		in = append(in, p)
	}
	sort.SliceStable(in, func(i, j int) bool { return in[i].T.Before(in[j].T) })
	var best int64
	for i := range in {
		for j := i + 1; j < len(in) && in[j].T.Sub(in[i].T) <= maxGap; j++ {
			if r := in[j].V - in[i].V; r > best {
				best = r
			}
		}
	}
	return best
}
