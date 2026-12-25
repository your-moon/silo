// Package alerts computes alert conditions from a host's latest scan (an
// agent only computes) and, on the pool server, routes them to webhooks
// (route.go, dispatch.go).
package alerts

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

const (
	Warn = "warn"
	Crit = "crit"
)

type Alert struct {
	Host    string `json:"host"`
	Key     string `json:"key"` // stable per condition, used to dedupe notifications
	Level   string `json:"level"`
	Message string `json:"message"`
}

type Input struct {
	Host      string
	Snap      *scan.Snapshot
	Forecasts map[string]forecast.Result // by mount
	Owners    []budget.Status
	Now       time.Time
	Interval  time.Duration
	Limits    config.Alerts    // already defaulted
	Headrooms map[string]int64 // bytes each mount keeps in reserve (plan.Headroom.Keep); optional
}

// reserveHint starts what a disk-warn alert says when the disk warns but cleanup will not act on it.
const reserveHint = " (reserve is "

// CleanupIdle is whether an alert's message says that cleanup does not act yet, because the disk's reserve is
// smaller than the free space it warns at. A reader of the API has only the message to go by.
func CleanupIdle(message string) bool { return strings.Contains(message, reserveHint) }

// idleHint is that hint, or empty when cleanup is due or the reserve is not known.
func idleHint(d scan.Disk, keep int64, warnPct float64) string {
	if keep <= 0 || d.Free < keep {
		return ""
	}
	startsAt := 100 * float64(d.Used+d.Free-keep) / float64(d.Used+d.Free)
	return fmt.Sprintf("%s%s, so cleanup starts at %.0f%%; raise disks.min_free to keep it under %.0f%%)", reserveHint, units.Human(keep), startsAt, warnPct)
}

func Compute(in Input) []Alert {
	var out []Alert
	add := func(key, level, msg string) {
		out = append(out, Alert{Host: in.Host, Key: in.Host + "/" + key, Level: level, Message: msg})
	}
	for _, d := range in.Snap.Disks {
		pct := d.UsedPct()
		switch {
		case pct >= in.Limits.CritPct:
			add("disk-crit:"+d.Mount, Crit, fmt.Sprintf("%s is %.0f%% used (%s free), at or above %.0f%%", d.Mount, pct, units.Human(d.Free), in.Limits.CritPct))
		case pct >= in.Limits.WarnPct:
			add("disk-warn:"+d.Mount, Warn, fmt.Sprintf("%s is %.0f%% used (%s free), at or above %.0f%%", d.Mount, pct, units.Human(d.Free), in.Limits.WarnPct)+idleHint(d, in.Headrooms[d.Mount], in.Limits.WarnPct))
		}
		if f, ok := in.Forecasts[d.Mount]; ok && f.HasDaysFull && f.DaysFull < in.Limits.DaysFull {
			add("days-full:"+d.Mount, Warn, fmt.Sprintf("%s fills in %.1f days at the 7-day rate (%s/day)", d.Mount, f.DaysFull, units.Human(int64(f.Rate7d))))
		}
	}
	for _, o := range budget.OverBudget(in.Owners) {
		add("budget:"+o.Owner, Warn, fmt.Sprintf("owner %s holds %s, %s over its budget of %s", o.Owner, units.Human(o.Total), units.Human(o.Over), units.Human(o.Max)))
	}
	if age := in.Now.Sub(in.Snap.SeenAt()); in.Interval > 0 && age > 3*in.Interval {
		add("stale", Warn, fmt.Sprintf("last scan reached the server %s ago, more than 3 scan intervals (%s)", age.Round(time.Minute), in.Interval))
	}
	skipped := 0
	for _, it := range in.Snap.Items {
		if strings.HasPrefix(it.StaleReason, "io pressure") {
			skipped++
		}
	}
	if skipped > 0 {
		add("walks-skipped", Warn, fmt.Sprintf("scan skipped walks: io pressure (%d directories show an older size)", skipped))
	}
	if la := in.Snap.LastApply; la != nil && la.Failed > 0 && in.Now.Sub(la.Time) < 24*time.Hour {
		add("apply-failed", Warn, fmt.Sprintf("last cleanup (%s ago) had %d failed actions out of %d; see the Last cleanup list", in.Now.Sub(la.Time).Round(time.Minute), la.Failed, la.Done+la.Failed))
	}
	if lc := in.Snap.LastCheck; lc != nil {
		switch lc.Result {
		case scan.CheckBelow:
			msg := "a disk is below its reserve and nothing else may be evicted"
			if lc.Detail != "" {
				msg = "below reserve after cleanup: " + lc.Detail
			}
			add("apply-below", Warn, msg)
		case scan.CheckError:
			covered := in.Snap.LastApply != nil && in.Snap.LastApply.Failed > 0 && !lc.Time.After(in.Snap.LastApply.Time)
			if !covered {
				msg := "last cleanup check failed"
				if lc.Detail != "" {
					msg += ": " + lc.Detail
				}
				add("apply-error", Warn, msg)
			}
		}
	}
	if a := in.Snap.Agent; a != nil {
		switch {
		case a.ConfigError != "":
			add("config-refused", Warn, a.ConfigError+"; the last good config stays in use")
		case a.ConfigNote != "":
			add("config-fallback", Warn, "using the "+a.ConfigSource+" config: "+a.ConfigNote)
		}
		for _, p := range a.SandboxProblems {
			add("sandbox:"+p, Warn, p)
		}
		for _, n := range a.ConfigIgnored {
			add("config-widening:"+n, Warn, "server config ignored, it would widen what this host may delete: "+n+" (edit /etc/silo/silo.yaml on the host to allow it)")
		}
	}
	if in.Snap.Partial {
		add("partial", Warn, "last scan is partial: a collector failed or could not read everything, sizes are lower bounds")
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Level == Crit && out[j].Level != Crit })
	return out
}

func HasCrit(as []Alert) bool {
	for _, a := range as {
		if a.Level == Crit {
			return true
		}
	}
	return false
}

// Overcommitted is the alert for a disk whose free space is below what the guest disk files it backs may still
// grow: the guests could fill it and stop every guest on it.
func Overcommitted(host, mount string, free, growth int64, note string) Alert {
	return Alert{Host: host, Key: host + "/overcommitted:" + mount, Level: Warn,
		Message: fmt.Sprintf("%s has %s free, below the %s it would need if its guests filled up (%s): overcommitted", mount, units.Human(free), units.Human(growth), note)}
}
