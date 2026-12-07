package scan

import (
	"sync/atomic"
	"time"
)

// IdleCutoffs are the ages the scan buckets evictable bytes by. The first is
// the 2 h protect-recent window: nothing younger is ever a candidate.
var IdleCutoffs = []time.Duration{2 * time.Hour, 24 * time.Hour, 72 * time.Hour, 7 * 24 * time.Hour, 14 * 24 * time.Hour, 30 * 24 * time.Hour}

// IdleBucket is the bytes of units not touched for at least Hours. Buckets
// are cumulative: the 7 d bucket includes the 14 d and 30 d bytes.
type IdleBucket struct {
	Hours int   `json:"hours"`
	Bytes int64 `json:"bytes"`
}

// Unit is what an evict mode deletes as one piece: a direct child (its newest
// mtime inside) or a single file. A zero Newest means "no mtime to go by",
// which counts as idle for every cutoff.
type Unit struct {
	Size   int64
	Newest time.Time
}

type idleAcc [6]atomic.Int64

func (a *idleAcc) add(u Unit, now time.Time) {
	for i, c := range IdleCutoffs {
		if u.Newest.IsZero() || now.Sub(u.Newest) >= c {
			a[i].Add(u.Size)
		}
	}
}

func (a *idleAcc) buckets() []IdleBucket {
	out := make([]IdleBucket, len(IdleCutoffs))
	for i, c := range IdleCutoffs {
		out[i] = IdleBucket{Hours: int(c / time.Hour), Bytes: a[i].Load()}
	}
	return out
}

// Buckets is the pure form of the walk's accumulation, for tests and callers
// that already hold the units.
func Buckets(units []Unit, now time.Time) []IdleBucket {
	var a idleAcc
	for _, u := range units {
		a.add(u, now)
	}
	return a.buckets()
}

// BytesIdle returns the bytes idle for at least hours in b (0 if no such bucket).
func BytesIdle(b []IdleBucket, hours int) int64 {
	for _, x := range b {
		if x.Hours == hours {
			return x.Bytes
		}
	}
	return 0
}
