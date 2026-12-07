package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Action is what a scan does with one directory cache.
type Action int

const (
	Walk        Action = iota // measure it now
	ReuseFresh                // not due yet: reuse the last measurement
	ReuseStale                // due, but skipped: reuse and say why
	NotMeasured               // due, skipped, and nothing to reuse: size unknown
)

// Decision is the result of Decide. Reason is set for ReuseStale and NotMeasured.
type Decision struct {
	Action Action
	Reason string
}

// DecideInput holds everything the reuse decision looks at.
type DecideInput struct {
	Now         time.Time
	Every       time.Duration // 0 = every scan
	HasPrev     bool
	PrevMeasure time.Time // when the previous measurement was taken
	Pressure    float64   // "full avg10"; negative = unknown
	MaxPressure float64
	BudgetSpent bool
}

// Decide is pure: due vs not due, pressure, budget, and no previous measurement.
func Decide(in DecideInput) Decision {
	due := in.Every <= 0 || !in.HasPrev || in.Now.Sub(in.PrevMeasure) >= in.Every
	if !due {
		return Decision{Action: ReuseFresh}
	}
	reason := ""
	switch {
	case in.Pressure >= 0 && in.Pressure >= in.MaxPressure:
		reason = fmt.Sprintf("io pressure %.0f%%", in.Pressure)
	case in.BudgetSpent:
		reason = "walk budget spent"
	}
	if reason == "" {
		return Decision{Action: Walk}
	}
	if !in.HasPrev { // a first walk under load can outlast the scan's timeout: record "not measured yet"
		return Decision{Action: NotMeasured, Reason: "not measured yet: " + reason}
	}
	return Decision{Action: ReuseStale, Reason: reason}
}

// ParsePSI reads /proc/pressure/io text and returns the avg10 of the "some"
// and "full" lines.
func ParsePSI(text string) (some, full float64, err error) {
	var gotSome, gotFull bool
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || (f[0] != "some" && f[0] != "full") {
			continue
		}
		for _, kv := range f[1:] {
			v, ok := strings.CutPrefix(kv, "avg10=")
			if !ok {
				continue
			}
			n, perr := strconv.ParseFloat(v, 64)
			if perr != nil {
				return 0, 0, fmt.Errorf("psi %s avg10: %w", f[0], perr)
			}
			if f[0] == "some" {
				some, gotSome = n, true
			} else {
				full, gotFull = n, true
			}
		}
	}
	if !gotSome || !gotFull {
		return 0, 0, fmt.Errorf("psi: no some/full avg10 in %q", text)
	}
	return some, full, nil
}

// IOPressure reads "full avg10" from /proc/pressure/io; ok is false where the
// file does not exist (not Linux, or PSI off) or cannot be parsed.
func IOPressure() (float64, bool) {
	b, err := os.ReadFile("/proc/pressure/io")
	if err != nil {
		return 0, false
	}
	_, full, err := ParsePSI(string(b))
	return full, err == nil
}

// lastMeasured finds, in the newest snapshot that has the item, the item and
// the time its size was measured. History is oldest first.
func lastMeasured(history []*Snapshot, id string) (Item, time.Time, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		for _, it := range history[i].Items {
			if it.ID == id && it.Kind == KindDir && !it.Unmeasured {
				return it, it.MeasuredTime(history[i].Time), true
			}
		}
	}
	return Item{}, time.Time{}, false
}

// Reasons a walk was cut short.
var (
	ErrBudgetSpent = errors.New("walk cut: budget")
	ErrIOPressure  = errors.New("walk cut: io pressure")
)

// walkWithLimits runs walk under a deadline of budget and cancels it when
// pressure() (read every `every`) reaches max. cause is nil when the walk was
// not cut.
func walkWithLimits(ctx context.Context, budget time.Duration, pressure func() (float64, bool), max float64, every time.Duration,
	walk func(context.Context) (DirStat, error)) (st DirStat, cause error, err error) {
	wctx, cancel := context.WithTimeoutCause(ctx, budget, ErrBudgetSpent)
	defer cancel()
	wctx, cancelCause := context.WithCancelCause(wctx)
	defer cancelCause(nil)
	done := make(chan struct{})
	defer close(done)
	if pressure != nil && every > 0 {
		go func() {
			tk := time.NewTicker(every)
			defer tk.Stop()
			for {
				select {
				case <-done:
					return
				case <-wctx.Done():
					return
				case <-tk.C:
					if p, ok := pressure(); ok && p >= max {
						cancelCause(ErrIOPressure)
						return
					}
				}
			}
		}()
	}
	st, err = walk(wctx)
	if wctx.Err() != nil {
		cause = context.Cause(wctx)
		if cause == nil || cause == context.Canceled {
			cause = ErrBudgetSpent
		}
	}
	return st, cause, err
}
