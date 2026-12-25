package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/budget"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func in(usedPct int64) Input {
	return Input{
		Host: "h", Now: now, Interval: 15 * time.Minute,
		Limits: config.Alerts{WarnPct: 85, CritPct: 95, DaysFull: 7},
		Snap:   &scan.Snapshot{Time: now, Disks: []scan.Disk{{Mount: "/", Size: 100, Used: usedPct, Free: 100 - usedPct}}},
	}
}

func keys(as []Alert) map[string]string {
	m := map[string]string{}
	for _, a := range as {
		m[a.Key] = a.Level
	}
	return m
}

func TestDiskThresholds(t *testing.T) {
	for pct, want := range map[int64]string{80: "", 84: "", 85: Warn, 94: Warn, 95: Crit, 99: Crit} {
		got := ""
		for _, a := range Compute(in(pct)) {
			got = a.Level
		}
		if got != want {
			t.Errorf("%d%%: %q want %q", pct, got, want)
		}
	}
}

// A disk can warn for ever while cleanup rightly does nothing, when its reserve is smaller than the free space it
// warns at. The alert then says so; it says nothing more when cleanup is due or the reserve is not known.
func TestDiskWarnSaysWhenCleanupIsNotDue(t *testing.T) {
	const gib = 1 << 30
	disk := scan.Disk{Mount: "/", Size: 150 * gib, Used: 132 * gib, Free: 18 * gib}
	const plain = "/ is 88% used (18.0 GiB free), at or above 85%"
	hint := plain + " (reserve is 12.0 GiB, so cleanup starts at 92%; raise disks.min_free to keep it under 85%)"
	for name, c := range map[string]struct {
		keep map[string]int64
		want string
		idle bool
	}{
		"free above the reserve": {map[string]int64{"/": 12 * gib}, hint, true},
		"free is the reserve":    {map[string]int64{"/": 18 * gib}, plain + " (reserve is 18.0 GiB, so cleanup starts at 88%; raise disks.min_free to keep it under 85%)", true},
		"free below the reserve": {map[string]int64{"/": 20 * gib}, plain, false},
		"no reserve":             {map[string]int64{"/": 0}, plain, false},
		"another mount's":        {map[string]int64{"/data": 12 * gib}, plain, false},
		"not known":              {nil, plain, false},
	} {
		i := in(0)
		i.Snap.Disks, i.Headrooms = []scan.Disk{disk}, c.keep
		as := Compute(i)
		if len(as) != 1 || as[0].Key != "h/disk-warn:/" || as[0].Level != Warn || as[0].Message != c.want {
			t.Errorf("%s: %+v, want %q", name, as, c.want)
			continue
		}
		if CleanupIdle(as[0].Message) != c.idle {
			t.Errorf("%s: CleanupIdle is not %v", name, c.idle)
		}
	}
}

func TestDaysUntilFullAlert(t *testing.T) {
	for days, want := range map[float64]bool{6.9: true, 7: false, 30: false} {
		i := in(50)
		i.Forecasts = map[string]forecast.Result{"/": {HasDaysFull: true, DaysFull: days, Rate7d: 1 << 30}}
		if got := len(Compute(i)) == 1; got != want {
			t.Errorf("%v days: alert=%v want %v", days, got, want)
		}
	}
	i := in(50)
	i.Forecasts = map[string]forecast.Result{"/": {DaysFull: 1}} // HasDaysFull false: shrinking or too few scans
	if len(Compute(i)) != 0 {
		t.Fatal("alert without a trusted forecast")
	}
}

func TestOverBudgetStaleAndPartial(t *testing.T) {
	i := in(50)
	i.Owners = []budget.Status{{Owner: "team-b", Total: 31, Max: 30, Over: 1, HasMax: true, Enforced: true}, {Owner: "ok", Total: 1, Max: 30, HasMax: true}}
	if k := keys(Compute(i)); len(k) != 1 || k["h/budget:team-b"] != Warn {
		t.Fatalf("%v", k)
	}
	i = in(50)
	i.Snap.Time = now.Add(-45 * time.Minute) // exactly 3 intervals: not stale
	if len(Compute(i)) != 0 {
		t.Fatal("3 intervals is not stale")
	}
	i.Snap.Time = now.Add(-46 * time.Minute)
	if k := keys(Compute(i)); k["h/stale"] != Warn {
		t.Fatalf("%v", k)
	}
	i = in(50)
	i.Snap.Partial = true
	if k := keys(Compute(i)); k["h/partial"] != Warn {
		t.Fatalf("%v", k)
	}
}

func TestExitCodeOnlyForCrit(t *testing.T) {
	if HasCrit(Compute(in(90))) || !HasCrit(Compute(in(96))) {
		t.Fatal("HasCrit")
	}
	as := Compute(func() Input { i := in(96); i.Snap.Partial = true; return i }())
	if as[0].Level != Crit {
		t.Fatal("crit sorts first")
	}
}

func TestWalksSkippedForPressureAlert(t *testing.T) {
	i := in(10)
	if _, ok := keys(Compute(i))["h/walks-skipped"]; ok {
		t.Fatal("no skip, no alert")
	}
	i.Snap.Items = []scan.Item{{ID: "a", Reused: true, StaleReason: "walk budget spent"}}
	if _, ok := keys(Compute(i))["h/walks-skipped"]; ok {
		t.Fatal("budget is not pressure")
	}
	i.Snap.Items = append(i.Snap.Items, scan.Item{ID: "b", Reused: true, StaleReason: "io pressure 81%"})
	if lv := keys(Compute(i))["h/walks-skipped"]; lv != Warn {
		t.Fatalf("level %q", lv)
	}
}

func TestFailedCleanupRaisesWarn(t *testing.T) {
	for name, c := range map[string]struct {
		la   *scan.LastApply
		want bool
	}{
		"no cleanup":           {nil, false},
		"clean run":            {&scan.LastApply{Time: now.Add(-time.Hour), Done: 3}, false},
		"failures, recent":     {&scan.LastApply{Time: now.Add(-time.Hour), Done: 3, Failed: 1}, true},
		"failures, old (>24h)": {&scan.LastApply{Time: now.Add(-25 * time.Hour), Failed: 1}, false},
	} {
		i := in(50)
		i.Snap.LastApply = c.la
		got := keys(Compute(i))["h/apply-failed"]
		if (got == Warn) != c.want || (got != "" && got != Warn) {
			t.Errorf("%s: level %q want alert=%v", name, got, c.want)
		}
	}
}

func TestAgentAlerts(t *testing.T) {
	i := in(50)
	if got := keys(Compute(i)); len(got) != 0 {
		t.Fatalf("no agent info, no alerts: %v", got)
	}
	i.Snap.Agent = &scan.Agent{ConfigSource: "server", Mode: "auto"}
	if got := keys(Compute(i)); len(got) != 0 {
		t.Fatalf("healthy agent: %v", got)
	}
	i.Snap.Agent = &scan.Agent{ConfigSource: "last-good", ConfigNote: "server unreachable"}
	if got := keys(Compute(i)); got["h/config-fallback"] != Warn {
		t.Errorf("last-good config must warn: %v", got)
	}
	i.Snap.Agent = &scan.Agent{ConfigSource: "last-good", ConfigNote: "x", ConfigError: "server config refused: mode: \"yolo\" is not auto, observe or paused"}
	got := keys(Compute(i))
	if got["h/config-refused"] != Warn || got["h/config-fallback"] != "" {
		t.Errorf("a refused config raises its own alert, once: %v", got)
	}
	i.Snap.Agent = &scan.Agent{SandboxProblems: []string{"clean root /var/lib/x not in the sandbox: re-run install.sh"}}
	if got := keys(Compute(i)); got["h/sandbox:clean root /var/lib/x not in the sandbox: re-run install.sh"] != Warn {
		t.Errorf("sandbox problem: %v", got)
	}
}

func TestStalenessCountsFromServerReceiveTime(t *testing.T) {
	i := in(50)
	i.Snap.Time = now.Add(-3 * time.Hour) // the host's clock is hours behind...
	i.Snap.ReceivedAt = now.Add(-5 * time.Minute)
	if len(Compute(i)) != 0 {
		t.Fatalf("a snapshot received 5 minutes ago is not stale whatever its own timestamp says: %v", keys(Compute(i)))
	}
	i.Snap.Time = now // ...or right, but the server has heard nothing for an hour
	i.Snap.ReceivedAt = now.Add(-time.Hour)
	if k := keys(Compute(i)); k["h/stale"] != Warn {
		t.Fatalf("%v", k)
	}
}

// A server config key that would widen what the host may delete is ignored (config.Narrow) and each one raises
// its own warning, with the way out, so nobody believes the server's setting took effect.
func TestConfigWideningRaisesOneWarningPerIgnoredKey(t *testing.T) {
	i := in(50)
	i.Snap.Agent = &scan.Agent{ConfigSource: "server", ConfigIgnored: []string{
		`apply.volumes "^shop_" ignored: not in the local file's allow-list`,
		"caches runner-builds (/home/gitlab-runner/builds/*): clean: true ignored, the local file does not list this path"}}
	var widening []Alert
	for _, a := range Compute(i) {
		if strings.HasPrefix(a.Key, "h/config-widening:") {
			widening = append(widening, a)
		}
	}
	if len(widening) != 2 {
		t.Fatalf("want one alert per ignored key: %+v", widening)
	}
	for _, a := range widening {
		if a.Level != Warn || !strings.Contains(a.Message, "/etc/silo/silo.yaml") || !strings.Contains(a.Message, "would widen what this host may delete") {
			t.Errorf("%+v", a)
		}
	}
	i.Snap.Agent = &scan.Agent{ConfigSource: "server"}
	for _, a := range Compute(i) {
		if strings.Contains(a.Key, "config-widening") {
			t.Fatalf("no ignored key, no alert: %+v", a)
		}
	}
}

func TestLastCheckBelowAndErrorRaiseAlerts(t *testing.T) {
	i := in(50)
	i.Snap.LastCheck = &scan.LastCheck{Time: now.Add(-5 * time.Minute), Result: scan.CheckBelow, Detail: "/ still 4.0 GiB short of its reserve"}
	if got := keys(Compute(i)); got["h/apply-below"] != Warn {
		t.Fatalf("below reserve must warn: %v", got)
	}
	i = in(50)
	i.Snap.LastCheck = &scan.LastCheck{Time: now.Add(-5 * time.Minute), Result: scan.CheckError, Detail: "docker api: refused"}
	if got := keys(Compute(i)); got["h/apply-error"] != Warn {
		t.Fatalf("check error without LastApply failure must warn: %v", got)
	}
	// When LastApply already recorded the same failure, apply-failed covers it without duplicating apply-error.
	i.Snap.LastApply = &scan.LastApply{Time: now.Add(-5 * time.Minute), Failed: 1}
	got := keys(Compute(i))
	if got["h/apply-failed"] != Warn || got["h/apply-error"] != "" {
		t.Fatalf("duplicate error alert: %v", got)
	}
}
