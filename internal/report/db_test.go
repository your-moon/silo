package report

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/scan"
)

func TestDBViews(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := &scan.DBStatus{Time: now.Add(-time.Minute), Engine: "postgres:18", Running: true, TmpfsCap: 4 << 30, Used: 1 << 30, Hits: 9, Builds: 1,
		Templates: []scan.DBTemplate{{Name: "tpl_aaaaaaaaaaaa", Key: "aaaaaaaaaaaa", Project: "g/p", Size: 100 << 20, BuiltAt: now.Add(-2 * time.Hour), BuildMS: 41000, Leases: 9}},
		Leases:    []scan.DBLease{{Name: "lease_aaaaaaaaaaaa_0", Project: "g/p", Holder: "12", Expires: now.Add(time.Hour), Size: 100 << 20}},
		Projects:  []scan.DBProject{{Project: "g/p", Hits: 9, Builds: 1, HitAvgMS: 38, BuildAvgMS: 41000}}}
	hd := []ci.HostData{{Name: "a", Snap: &scan.Snapshot{DB: st}}, {Name: "no-db", Snap: &scan.Snapshot{}}}
	v := dbViews(hd, now)
	if len(v) != 1 || v[0].Host != "a" {
		t.Fatalf("only a host with an engine has a section: %+v", v)
	}
	if !strings.Contains(v[0].Rate, "90%") || v[0].Bad || v[0].Templates[0].Build != "41s" || v[0].Leases[0].Left != "1h" && !strings.Contains(v[0].Leases[0].Left, "1") {
		t.Fatalf("%+v", v[0])
	}
	if v[0].Projects[0].HitMS != "38 ms" {
		t.Fatalf("%+v", v[0].Projects)
	}
	st.Time = now.Add(-time.Hour)
	if v = dbViews(hd, now); !v[0].Bad || !strings.Contains(v[0].Note, "has not reported") {
		t.Fatalf("a silent daemon must be flagged: %+v", v[0])
	}
	st.Time, st.Running, st.Note = now, false, "connection refused"
	if v = dbViews(hd, now); !v[0].Bad || !strings.Contains(v[0].Note, "did not answer") {
		t.Fatalf("a dead engine must be flagged: %+v", v[0])
	}
}

func TestCachesPageShowsWarmDatabases(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := &scan.DBStatus{Time: now, Engine: "postgres:18", Running: true, TmpfsCap: 4 << 30, Hits: 3, Builds: 1,
		Templates: []scan.DBTemplate{{Key: "aaaaaaaaaaaa", Project: "g/p", Size: 5 << 20, BuiltAt: now.Add(-time.Hour), BuildMS: 1500}},
		Projects:  []scan.DBProject{{Project: "g/p", Hits: 3, Builds: 1, HitAvgMS: 20, BuildAvgMS: 1500}}}
	pg := Caches(now, FleetOpts{CI: []ci.HostData{{Name: "db-host", Snap: &scan.Snapshot{DB: st}}}})
	if len(pg.DBs) != 1 || !strings.Contains(pg.DBs[0].Rate, "75% of 4 leases") || pg.DBs[0].Templates[0].Name != "aaaaaaaaaaaa" || pg.DBs[0].Templates[0].Build != "1.5s" {
		t.Errorf("%+v", pg.DBs)
	}
}

// The snapshot is up to a scan interval old, so the status in it is too: that says nothing about the daemon.
func TestDBViewsStaleness(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name                    string
		scan, received, db, pls time.Time
		bad                     bool
	}{
		{name: "scan 10 minutes ago, the daemon was fine then", scan: ago(10 * time.Minute), db: ago(10*time.Minute + 30*time.Second)},
		{name: "scan 14 minutes ago, status exactly at the limit", scan: ago(14 * time.Minute), db: ago(19 * time.Minute)},
		{name: "scan 2 minutes ago, the daemon was silent by then", scan: ago(2 * time.Minute), db: ago(8 * time.Minute), bad: true},
		{name: "a long scan read the status after it began", scan: ago(14 * time.Minute), received: ago(10 * time.Minute), db: ago(11 * time.Minute), pls: ago(time.Second)},
		{name: "pulse: a minute old", scan: ago(12 * time.Minute), db: ago(time.Minute), pls: ago(time.Second)},
		{name: "pulse: the daemon stopped after the scan", scan: ago(12 * time.Minute), db: ago(6 * time.Minute), pls: ago(time.Second), bad: true},
		{name: "newer than the scan, pulse time not known", scan: ago(12 * time.Minute), db: ago(6 * time.Minute), bad: true},
		{name: "the pulses stopped, not the daemon", scan: ago(14 * time.Minute), db: ago(8 * time.Minute), pls: ago(7 * time.Minute)},
	} {
		h := ci.HostData{Name: "a", Pulse: c.pls, Snap: &scan.Snapshot{Time: c.scan, ReceivedAt: c.received, DB: &scan.DBStatus{Time: c.db, Running: true}}}
		if v := dbViews([]ci.HostData{h}, now)[0]; v.Bad != c.bad || c.bad != strings.Contains(v.Note, "has not reported") {
			t.Errorf("%s: bad %v, note %q", c.name, v.Bad, v.Note)
		}
	}
}
