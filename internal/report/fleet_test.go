package report

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/scan"
)

func names(rows []FleetRow) string {
	var p []string
	for _, r := range rows {
		p = append(p, r.Host)
	}
	return strings.Join(p, " ")
}

func TestFleetOrderIsCritThenDaysThenRatio(t *testing.T) {
	gib := int64(1 << 30)
	days := func(d float64) FleetRow {
		return FleetRow{HasDays: true, DaysFull: d, Free: 50 * gib, Keep: 10 * gib, HasKeep: true}
	}
	ratio := func(free int64) FleetRow { return FleetRow{Free: free * gib, Keep: 10 * gib, HasKeep: true} }
	mk := func(host string, r FleetRow, crit int) FleetRow { r.Host, r.Crit = host, crit; return r }
	rows := []FleetRow{
		mk("g-nokeep", FleetRow{Free: gib}, 0),
		mk("a-10d", days(10), 0),
		mk("f-ratio-2", ratio(20), 0),
		mk("b-crit-nodays", ratio(30), 1),
		mk("d-3d", days(3), 0),
		mk("c-crit-2d", days(2), 2),
		mk("e-ratio-half", ratio(5), 0),
		mk("a2-10d-tie", days(10), 0),
	}
	SortRows(rows)
	want := "c-crit-2d b-crit-nodays d-3d a-10d a2-10d-tie e-ratio-half f-ratio-2 g-nokeep"
	if got := names(rows); got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
}

func host(name string, pct int64, seen time.Duration, mut func(*scan.Snapshot)) *insight.Host {
	s := &scan.Snapshot{Time: now, Host: name, SchemaVersion: 1,
		Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 100 << 30, Used: pct << 30, Free: (100 - pct) << 30}}}
	if mut != nil {
		mut(s)
	}
	pts := map[string][]forecast.Point{"/": {{T: now.Add(-3 * time.Hour), V: (pct - 1) << 30}, {T: now.Add(-2 * time.Hour), V: pct << 30}, {T: now.Add(-time.Hour), V: pct << 30}, {T: now, V: pct << 30}}}
	return insight.Compute(s, nil, nil, pts, nil, config.Default(), now.Add(seen), 0)
}

func TestWorstDiskIsSoonestToFillThenLeastHeadroom(t *testing.T) {
	h := host("h", 50, 0, func(s *scan.Snapshot) {
		s.Disks = append(s.Disks, scan.Disk{Mount: "/data", FS: "xfs", Size: 100 << 30, Used: 96 << 30, Free: 4 << 30})
	})
	h.Disks[0].F = forecast.Result{DaysFull: 3, HasDaysFull: true}
	h.Disks[1].F = forecast.Result{}
	r := Row(h, FleetOpts{})
	if r.Mount != "/" || !r.HasDays || r.DaysFull != 3 {
		t.Errorf("a disk that fills in 3 days beats one that is fuller but not growing: %+v", r)
	}
	h.Disks[0].F = forecast.Result{}
	r = Row(h, FleetOpts{})
	if r.Mount != "/data" {
		t.Errorf("with no forecast the tightest disk is worst: %+v", r)
	}
}

func TestFleetPageRowsAlertsAndFlags(t *testing.T) {
	okHost := host("calm-1", 40, 0, nil)
	crit := host("hot-1", 97, 0, func(s *scan.Snapshot) {
		s.Agent = &scan.Agent{Version: "v1", Mode: "observe"}
		s.LastApply = &scan.LastApply{Time: now.Add(-3 * time.Hour), Done: 1, FreedBytes: 1 << 30}
	})
	skewed := host("skew-1", 40, 0, func(s *scan.Snapshot) {
		s.Time = now.Add(-9 * time.Minute) // the host's clock is behind...
		s.ReceivedAt = now                 // ...the server heard it just now
	})
	pg := Fleet([]*insight.Host{okHost, skewed, crit}, []string{"gone-host"}, now, FleetOpts{
		ServerVersion: "v2",
		Meta:          map[string]HostMeta{"calm-1": {Legacy: true}},
		Failures:      []alerts.Failure{{Webhook: "https://chat.example", Event: "firing", Key: "x/stale", Error: "gave up", Time: now.Add(-time.Minute), Pending: 2}},
	})
	if len(pg.Rows) != 3 || pg.Rows[0].Host != "hot-1" || pg.Rows[0].Crit == 0 {
		t.Fatalf("the host with the crit alert must be first: %+v", pg.Rows)
	}
	if r := pg.Rows[0]; !r.Drift || r.Cleanup != "3h ago, 1.0 GiB freed" || strings.Join(r.Flags, ";") != "mode observe" || !r.Meter.Below {
		t.Errorf("%+v", r)
	}
	flags := map[string]string{}
	for _, r := range pg.Rows {
		flags[r.Host] = strings.Join(r.Flags, ";")
	}
	if flags["calm-1"] != "legacy token" || flags["skew-1"] != "clock -9m0s off the server's" {
		t.Errorf("flags %v", flags)
	}
	// the page says what the alerts are, critical ones first, not only how many
	if len(pg.Alerts) == 0 || pg.Alerts[0].Host != "hot-1" || pg.Alerts[0].Tone != "danger" || pg.Alerts[0].Message == "" {
		t.Errorf("alerts %+v", pg.Alerts)
	}
	if len(pg.Missing) != 1 || len(pg.Failures) != 1 || pg.Failures[0].When != "1m ago" {
		t.Errorf("missing %v, failures %+v", pg.Missing, pg.Failures)
	}
}

func TestAFailedCleanupSaysSo(t *testing.T) {
	r := Row(host("h", 40, 0, func(s *scan.Snapshot) {
		s.LastApply = &scan.LastApply{Time: now.Add(-3 * time.Hour), Done: 1, Failed: 2, FreedBytes: 1 << 30}
	}), FleetOpts{})
	if !r.CleanupFailed || r.Cleanup != "3h ago, 1.0 GiB freed, 2 failed" {
		t.Errorf("%+v", r)
	}
}

func TestStaleFlagUsesServerReceiveTime(t *testing.T) {
	h := host("h", 40, 0, func(s *scan.Snapshot) {
		s.Time = now.Add(-5 * time.Hour) // wrong host clock
		s.ReceivedAt = now
	})
	if r := Row(h, FleetOpts{}); r.Stale || r.ScanAge != 0 {
		t.Errorf("a snapshot the server just got is not stale: %+v", r)
	}
	h = host("h", 40, 2*time.Hour, nil) // the server has heard nothing for 2 h
	if r := Row(h, FleetOpts{}); !r.Stale {
		t.Errorf("silent for 2 h must be stale: %+v", r)
	}
}

// /boot is full on every host and says nothing about CI: the worst disk is picked among the mounts that hold
// scanned items (a cache, a clean root, Docker), and falls back to every disk while nothing is scanned.
func TestWorstDiskIgnoresDisksHoldingNoCacheOrDocker(t *testing.T) {
	disks := func(s *scan.Snapshot) {
		s.Disks = []scan.Disk{
			{Mount: "/boot", FS: "ext4", Size: 1 << 30, Used: 990 << 20, Free: 34 << 20}, // the fullest by far
			{Mount: "/", FS: "ext4", Size: 100 << 30, Used: 50 << 30, Free: 50 << 30},
			{Mount: "/srv/ci/data", FS: "xfs", Size: 200 << 30, Used: 170 << 30, Free: 30 << 30},
		}
	}
	h := host("h", 50, 0, func(s *scan.Snapshot) {
		disks(s)
		s.Items = []scan.Item{{ID: "dir:/a", Kind: scan.KindDir, Mount: "/srv/ci/data", Size: 1}, {ID: "volume:v", Kind: scan.KindVolume, Mount: "/", Size: 1}}
	})
	if r := Row(h, FleetOpts{}); r.Mount != "/srv/ci/data" {
		t.Errorf("worst disk %q: /boot holds no cache and must not be ranked, /srv/ci/data is the tightest of the rest", r.Mount)
	}
	h = host("h", 50, 0, func(s *scan.Snapshot) { disks(s) }) // nothing scanned yet: every disk counts
	if r := Row(h, FleetOpts{}); r.Mount != "/boot" {
		t.Errorf("with no scanned items every disk counts, got %q", r.Mount)
	}
}
