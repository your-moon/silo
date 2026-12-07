package report

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/insight"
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

func TestFleetPageShowsWarmDatabasesAndEscapes(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := &scan.DBStatus{Time: now, Engine: "postgres:18", Running: true, TmpfsCap: 4 << 30, Hits: 3, Builds: 1,
		Templates: []scan.DBTemplate{{Key: "aaaaaaaaaaaa", Project: "g/<p>", Size: 5 << 20, BuiltAt: now.Add(-time.Hour), BuildMS: 1500}},
		Projects:  []scan.DBProject{{Project: "g/<p>", Hits: 3, Builds: 1, HitAvgMS: 20, BuildAvgMS: 1500}}}
	h := host("db-host", 40, 0, func(s *scan.Snapshot) { s.DB = st })
	var b bytes.Buffer
	if err := Fleet(&b, []*insight.Host{h}, nil, now, FleetOpts{CI: []ci.HostData{{Name: "db-host", Snap: h.Snap}}}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"Warm databases", "aaaaaaaaaaaa", "75% of 4 leases", "g/&lt;p&gt;", "1.5s"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "g/<p>") {
		t.Error("project name not escaped")
	}
}
