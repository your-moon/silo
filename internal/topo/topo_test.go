package topo

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

const gib = int64(1 << 30)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func backing(name string, cfg *config.Config, disks ...scan.GuestDisk) HostIn {
	return HostIn{Name: name, Cfg: cfg, Snap: &scan.Snapshot{Host: name, Time: t0, Hardware: &scan.Hardware{GuestDisks: disks}}}
}

func guest(name, uuid string, free int64) HostIn {
	return HostIn{Name: name, Cfg: config.Default(), Snap: &scan.Snapshot{Host: name, Time: t0,
		Disks:    []scan.Disk{{Mount: "/", Size: 100 * gib, Used: 100*gib - free, Free: free}},
		Hardware: &scan.Hardware{VMUUID: uuid}}}
}

func disk(path, uuid string, virtual, allocated int64) scan.GuestDisk {
	return scan.GuestDisk{Path: path, Format: "raw", Virtual: virtual, Allocated: allocated, UUID: uuid, Mount: "/srv/ci/data"}
}

func TestJoinByUUIDAndConfigWins(t *testing.T) {
	b := backing("ci-1", config.Default(),
		disk("/srv/ci/data/a.img", "AAAA-1111", 100*gib, 60*gib), // matched by uuid (case differs)
		disk("/srv/ci/data/b.img", "ffff-0000", 50*gib, 10*gib),  // nobody has this uuid
		disk("/srv/ci/data/c.img", "aaaa-1111", 20*gib, 5*gib))   // uuid says A, config says C-host
	b.Cfg.Guests = []config.Guest{{Disk: "/srv/ci/data/c.img", Host: "host-c"}}
	links := Join([]HostIn{b, guest("host-a", "aaaa-1111", 40*gib), guest("host-c", "", 10*gib)})
	want := map[string][2]string{"/srv/ci/data/a.img": {"host-a", "uuid"}, "/srv/ci/data/b.img": {"", ""}, "/srv/ci/data/c.img": {"host-c", "config"}}
	if len(links) != 3 {
		t.Fatalf("links %+v", links)
	}
	for _, l := range links {
		if w := want[l.Disk]; l.Guest != w[0] || l.Via != w[1] {
			t.Errorf("%s -> guest %q via %q, want %q via %q", l.Disk, l.Guest, l.Via, w[0], w[1])
		}
	}
}

func TestJoinNeverMatchesAHostToItself(t *testing.T) {
	b := backing("ci-1", config.Default(), disk("/srv/ci/data/a.img", "x-1", 10*gib, gib))
	b.Snap.Hardware.VMUUID = "x-1"
	if l := Join([]HostIn{b}); l[0].Guest != "" {
		t.Fatalf("matched itself: %+v", l[0])
	}
}

func fresh(free int64) GuestState {
	return GuestState{Free: free, Age: 5 * time.Minute, Interval: 15 * time.Minute, Known: true}
}

// The rule: per guest min(room, guest free) when its snapshot is fresh (<= 3 intervals), else room.
func TestGuestGrowthRule(t *testing.T) {
	one := []Link{{Guest: "g", Virtual: 101 * gib, Allocated: 67 * gib}} // room 34
	for name, c := range map[string]struct {
		st   GuestState
		want int64
	}{
		"guest has less free than the room":    {fresh(20 * gib), 20 * gib},
		"guest has more free than the room":    {fresh(50 * gib), 34 * gib},
		"guest full":                           {fresh(0), 0},
		"exactly 3 intervals old is fresh":     {GuestState{Free: 10 * gib, Age: 45 * time.Minute, Interval: 15 * time.Minute, Known: true}, 10 * gib},
		"one second past 3 intervals is stale": {GuestState{Free: 10 * gib, Age: 45*time.Minute + time.Second, Interval: 15 * time.Minute, Known: true}, 34 * gib},
		"no snapshot at all":                   {GuestState{}, 34 * gib},
	} {
		got, parts := GuestGrowth(one, map[string]GuestState{"g": c.st})
		if got != c.want {
			t.Errorf("%s: %d GiB, want %d", name, got/gib, c.want/gib)
		}
		if got > 0 && len(parts) != 1 {
			t.Errorf("%s: parts %+v", name, parts)
		}
	}
}

func TestGuestGrowthSumsGuestsAndFilesAndFallsBackForUnknownGuests(t *testing.T) {
	links := []Link{
		{Guest: "a", Virtual: 100 * gib, Allocated: 90 * gib}, // room 10
		{Guest: "a", Virtual: 20 * gib, Allocated: 15 * gib},  // room 5 more: a has 15 room in total
		{Guest: "b", Virtual: 50 * gib, Allocated: 10 * gib},  // room 40
		{Guest: "", Virtual: 8 * gib, Allocated: 2 * gib},     // unmatched: room 6, nothing to cap it
		{Guest: "c", Virtual: 10 * gib, Allocated: 12 * gib},  // sparse accounting oddity: no negative room
	}
	got, parts := GuestGrowth(links, map[string]GuestState{"a": fresh(100 * gib), "b": fresh(7 * gib)})
	if got != (15+7+6)*gib {
		t.Fatalf("total %d GiB, want 28: %+v", got/gib, parts)
	}
	basis := map[string]string{}
	for _, p := range parts {
		basis[p.Guest] = p.Basis
	}
	if basis["a"] != "free" || basis["b"] != "free" || basis[""] != "virtual-allocated" {
		t.Errorf("basis %v", basis)
	}
}

func TestGrowthsAreForTheBackingHostAndMount(t *testing.T) {
	links := []Link{
		{Backing: "sb", Mount: "/srv/ci/data", Guest: "g", Virtual: 100 * gib, Allocated: 60 * gib},
		{Backing: "sb", Mount: "/", Guest: "g", Virtual: 10 * gib, Allocated: 9 * gib},
		{Backing: "other", Mount: "/srv/ci/data", Guest: "g", Virtual: 100 * gib, Allocated: 0},
		{Backing: "sb", Mount: "", Guest: "g", Virtual: 100 * gib, Allocated: 0}, // not on a known disk: no mount to charge
	}
	m := Growths("sb", links, map[string]GuestState{"g": fresh(500 * gib)})
	if len(m) != 2 || m["/srv/ci/data"].Bytes != 40*gib || m["/"].Bytes != gib {
		t.Fatalf("%+v", m)
	}
	if got := m["/srv/ci/data"].Note; got != "guest g may still grow 40.0 GiB" {
		t.Errorf("note %q", got)
	}
}

func TestNoteForSeveralGuests(t *testing.T) {
	n := Note([]Part{{Guest: "a", Bytes: 10 * gib}, {Guest: "", Bytes: 5 * gib}}, 15*gib)
	if !strings.Contains(n, "guests may still grow 15.0 GiB") || !strings.Contains(n, "a 10.0 GiB") || !strings.Contains(n, "unmatched guest disk 5.0 GiB") {
		t.Fatal(n)
	}
}

func TestGuestStatesUseSnapshotAgeAndInterval(t *testing.T) {
	g := guest("g", "", 30*gib)
	g.Cfg.ScanInterval = "10m"
	st := GuestStates([]HostIn{g}, t0.Add(31*time.Minute))["g"]
	if st.Free != 30*gib || st.Age != 31*time.Minute || st.Interval != 10*time.Minute || st.Fresh() {
		t.Fatalf("%+v fresh=%v", st, st.Fresh())
	}
}

func TestEffectivePSI(t *testing.T) {
	host := func(full float64, age int64) *HostPSI { return &HostPSI{Host: "sb", Full: full, AgeSeconds: age} }
	for name, c := range map[string]struct {
		own   float64
		ownOK bool
		host  *HostPSI
		el    time.Duration
		want  float64
		ok    bool
	}{
		"host higher and fresh wins":     {10, true, host(60, 30), 0, 60, true},
		"own higher wins":                {70, true, host(60, 30), 0, 70, true},
		"host exactly 5 min old counts":  {10, true, host(60, 300), 0, 60, true},
		"host 301 s old is ignored":      {10, true, host(60, 301), 0, 10, true},
		"the reading ages during a scan": {10, true, host(60, 120), 3*time.Minute + time.Second, 10, true},
		"own unreadable, host fresh":     {0, false, host(60, 10), 0, 60, true},
		"own unreadable, host stale":     {0, false, host(60, 999), 0, 0, false},
		"no host reading":                {10, true, nil, 0, 10, true},
	} {
		got, ok := EffectivePSI(c.own, c.ownOK, c.host, c.el)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: %v %v, want %v %v", name, got, ok, c.want, c.ok)
		}
	}
}

func TestNewestSample(t *testing.T) {
	a, b := Sample{Full: 1, At: t0}, Sample{Full: 2, At: t0.Add(time.Minute)}
	if Newest(a, b).Full != 2 || Newest(b, a).Full != 2 || Newest(Sample{}, a).Full != 1 {
		t.Fatal("newest sample must win, zero never")
	}
}

func TestDescribeHardwareAndServices(t *testing.T) {
	b := backing("sb", config.Default(), disk("/srv/ci/data/g.img", "u-1", 101*gib, 67*gib))
	b.Snap.Items = []scan.Item{{ID: "dir:/m", Kind: scan.KindDir, Service: "mirror", Size: 30 * gib}}
	b.Week = &scan.Snapshot{Host: "sb", Time: t0.Add(-7 * 24 * time.Hour), Items: []scan.Item{{ID: "dir:/m", Kind: scan.KindDir, Service: "mirror", Size: 23 * gib}}}
	g := guest("g", "u-1", 20*gib)
	svc := []config.Service{{Name: "mirror", Host: "sb", Path: "/m", Kind: "mirror", Serves: []string{"runners", "lone"}},
		{Name: "bk", Host: "sb", Container: "buildx_state", Kind: "buildkit"}}
	v := Describe([]HostIn{b, g}, svc, func(grp string) []string {
		if grp == "runners" {
			return []string{"g", "sb"}
		}
		return nil
	})
	if h := v.Hardware["g"]; !h.Guest || h.Backing != "sb" || !strings.Contains(h.Text(), "guest of sb (disk file /srv/ci/data/g.img, virtual 101.0 GiB, allocated 67.0 GiB, matched by uuid)") {
		t.Errorf("guest line: %q", h.Text())
	}
	if h := v.Hardware["sb"]; !strings.Contains(h.Text(), "backs g (/srv/ci/data/g.img on /srv/ci/data") {
		t.Errorf("backing line: %q", h.Text())
	}
	if (HardwareLine{}).Text() != "physical" {
		t.Error("a host with no links is physical")
	}
	m := v.Services[0]
	if !m.HasSize || m.Size != 30*gib || !m.HasRate || m.PerDay != float64(7*gib)/7 || m.UsedBy != "runners (g, sb), lone" {
		t.Errorf("service row %+v", m)
	}
	if v.Services[1].HasSize || v.Services[1].Where != "container buildx_state" {
		t.Errorf("container service %+v", v.Services[1])
	}
}

func TestGuestInAutoModeCountsOnlyFreeAboveItsReserve(t *testing.T) {
	const G = int64(1) << 30
	// A guest: / 31.5 GiB free, keeps 12 GiB, burst 0.1 GiB; its file can still grow 34 GiB.
	if got, want := GuestUsable(31*G+G/2, 12*G, G/10), 19*G+G/2+G/10; got != want {
		t.Fatalf("usable %d want %d", got, want)
	}
	if GuestUsable(5*G, 12*G, G/10) != G/10 || GuestUsable(G/20, 12*G, G/10) != G/20 {
		t.Fatal("below its reserve only a burst counts, never more than its free space")
	}
	links := []Link{{Guest: "g", Virtual: 101 * G, Allocated: 67 * G}}
	guarded := map[string]GuestState{"g": {Free: 31*G + G/2, Usable: 19*G + G/2 + G/10, Guarded: true, Known: true, Interval: 15 * time.Minute}}
	if total, _ := GuestGrowth(links, guarded); total != 19*G+G/2+G/10 {
		t.Fatalf("auto guest growth %d", total)
	}
	open := map[string]GuestState{"g": {Free: 31*G + G/2, Usable: 19*G + G/2 + G/10, Guarded: false, Known: true, Interval: 15 * time.Minute}}
	if total, _ := GuestGrowth(links, open); total != 31*G+G/2 {
		t.Fatalf("observe/paused guest: all its free space counts, got %d", total)
	}
}
