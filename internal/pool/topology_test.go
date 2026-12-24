package pool

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/agentcfg"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
)

const gib = int64(1 << 30)

const topoFleet = `
defaults:
  scan_interval: 15m
  services:
    - {name: athens, host: ci-1, path: /srv/ci/data/ci-cache/athens, kind: proxy, serves: [runners]}
groups:
  runners:
    hosts: [ci-1, ci-2]
hosts:
  ci-1:
    mode: auto
    guests:
      - {disk: /srv/ci/data/ci-2.img, host: ci-2}
  ci-2:
    mode: auto
`

// pushHW pushes a snapshot of host with the given mutation.
func (e *env) pushHW(t *testing.T, tok, host string, age time.Duration, mut func(*scan.Snapshot)) {
	t.Helper()
	code, body, _ := e.req(t, "POST", "/api/v1/snapshots", "Bearer "+tok, snapJSON(host, age, mut))
	if code != 201 {
		t.Fatalf("push %s: %d %s", host, code, body)
	}
}

func (e *env) peers(t *testing.T, tok, host string, hdr map[string]string) topo.Peers {
	t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/config/"+host, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("config %s: %d", host, resp.StatusCode)
	}
	var p topo.Peers
	if h := resp.Header.Get(agentcfg.PeersHeader); h != "" {
		if err := json.Unmarshal([]byte(h), &p); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func topoEnv(t *testing.T, guestFree int64, guestAge time.Duration) (*env, string, string) {
	t.Helper()
	e := newEnv(t)
	os.WriteFile(e.fleet, []byte(topoFleet), 0o644)
	sb, t1 := e.join(t, "ci-1"), e.join(t, "ci-2")
	psi := 40.0
	e.pushHW(t, sb, "ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Disks = []scan.Disk{{Mount: "/srv/ci/data", FS: "ext4", Size: 234 * gib, Used: 190 * gib, Free: 44 * gib}}
		s.Items = []scan.Item{{ID: "dir:/srv/ci/data/ci-cache/athens", Name: "athens", Kind: scan.KindDir, Path: "/srv/ci/data/ci-cache/athens", Mount: "/srv/ci/data",
			Owner: "shared-service", Service: "athens", Size: 12 * gib}}
		s.IOFull = &psi
		s.Hardware = &scan.Hardware{GuestDisks: []scan.GuestDisk{{Path: "/srv/ci/data/ci-2.img", Format: "raw", Virtual: 101 * gib, Allocated: 67 * gib, Mount: "/srv/ci/data"}}}
	})
	e.pushHW(t, t1, "ci-2", guestAge, func(s *scan.Snapshot) {
		s.Disks = []scan.Disk{{Mount: "/", FS: "ext4", Size: 97 * gib, Used: 97*gib - guestFree, Free: guestFree}}
		s.Items = nil
	})
	return e, sb, t1
}

func TestConfigFetchTellsTheBackingHostWhatItsGuestMayGrow(t *testing.T) {
	// guest has 20 GiB free, the file has 34 GiB of room: growth is the smaller, 20
	e, sb, _ := topoEnv(t, 20*gib, time.Minute)
	g := e.peers(t, sb, "ci-1", nil).Guests["/srv/ci/data"]
	if g.Bytes != 20*gib || g.Note != "guest ci-2 may still grow 20.0 GiB" {
		t.Fatalf("%+v", g)
	}
	// 50 GiB free in the guest: the file's room (101-67) is the cap
	e, sb, _ = topoEnv(t, 50*gib, time.Minute)
	if g := e.peers(t, sb, "ci-1", nil).Guests["/srv/ci/data"]; g.Bytes != 34*gib {
		t.Fatalf("%+v", g)
	}
	// the guest has not reported for an hour (> 3 scan intervals): the file's room, not the guest's word
	e, sb, _ = topoEnv(t, 5*gib, time.Hour)
	if g := e.peers(t, sb, "ci-1", nil).Guests["/srv/ci/data"]; g.Bytes != 34*gib {
		t.Fatalf("stale guest: %+v", g)
	}
}

func TestConfigFetchGivesTheGuestItsBackingHostsPressureAndAge(t *testing.T) {
	e, sb, t1 := topoEnv(t, 20*gib, time.Minute)
	// the backing host's newest reading is its scan's: 40 %, a minute old (the guest's own fetch is not a reading of it)
	p := e.peers(t, t1, "ci-2", map[string]string{agentcfg.IOFullHeader: "3.5"})
	if p.HostPSI == nil || p.HostPSI.Host != "ci-1" || p.HostPSI.Full != 40 || p.HostPSI.AgeSeconds != 60 {
		t.Fatalf("%+v", p.HostPSI)
	}
	if len(p.Guests) != 0 {
		t.Errorf("a guest backs nothing: %+v", p.Guests)
	}
	// the backing host reports a newer reading with its own config fetch: that one wins
	e.s.Now = func() time.Time { return now.Add(30 * time.Second) }
	e.peers(t, sb, "ci-1", map[string]string{agentcfg.IOFullHeader: "77.25"})
	e.s.Now = func() time.Time { return now.Add(40 * time.Second) }
	p = e.peers(t, t1, "ci-2", nil)
	if p.HostPSI == nil || p.HostPSI.Full != 77.25 || p.HostPSI.AgeSeconds != 10 {
		t.Fatalf("%+v", p.HostPSI)
	}
	// garbage or out-of-range readings are ignored, and an older reading never replaces a newer one
	e.peers(t, sb, "ci-1", map[string]string{agentcfg.IOFullHeader: "abc"})
	e.peers(t, sb, "ci-1", map[string]string{agentcfg.IOFullHeader: "150"})
	if p = e.peers(t, t1, "ci-2", nil); p.HostPSI.Full != 77.25 {
		t.Fatalf("%+v", p.HostPSI)
	}
	// a reading older than the 5 minute rule is still reported with its age: the guest decides
	e.s.Now = func() time.Time { return now.Add(20 * time.Minute) }
	if p = e.peers(t, t1, "ci-2", nil); p.HostPSI == nil || p.HostPSI.AgeSeconds != 1170 {
		t.Fatalf("%+v", p.HostPSI)
	}
}

func TestPageShowsHardwareServicesAndTheGuestTermInKeeps(t *testing.T) {
	e, _, _ := topoEnv(t, 20*gib, time.Minute)
	code, page, _ := e.req(t, "GET", "/api/v1/ui/hosts", "", nil)
	if code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{`"Services":[`, "athens", "/srv/ci/data/ci-cache/athens", "12.0 GiB", "runners (ci-1, ci-2)"} {
		if !strings.Contains(page, want) {
			t.Errorf("fleet page lacks %q", want)
		}
	}
	_, guest, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-2", "", nil)
	_, backing, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-1", "", nil)
	for _, want := range []string{
		`"Hardware":"guest of ci-1 (disk file /srv/ci/data/ci-2.img, virtual 101.0 GiB, allocated 67.0 GiB, matched by config)"`,
	} {
		if !strings.Contains(guest, want) {
			t.Errorf("guest page lacks %q", want)
		}
	}
	for _, want := range []string{
		"backs ci-2 (/srv/ci/data/ci-2.img on /srv/ci/data",
		// guest_headroom is off by default: the disk keeps its own 5% = 11.7 GiB; the guest's 20 GiB is an alert input
		"keeps \\u003e= 11.7 GiB free",
	} {
		if !strings.Contains(backing, want) {
			t.Errorf("backing host page lacks %q", want)
		}
	}
	// 44 GiB free is above own 11.7 + guest 20 = 31.7: no overcommit alert
	if strings.Contains(backing, "overcommitted") {
		t.Error("false overcommit alert")
	}
}

func TestPageAlertsWhenTheBackingDiskIsOvercommitted(t *testing.T) {
	e, _, _ := topoEnv(t, 60*gib, time.Minute) // growth 34 GiB (file room) + own 11.7 = 45.7 GiB > 44 free
	if _, page, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-1", "", nil); !strings.Contains(page, "/srv/ci/data has 44.0 GiB free, below the 45.7 GiB it would need if its guests filled up") {
		t.Fatal("the guests' growth on top of the disk's own reserve does not fit: alert expected")
	}
	// the backing disk now has only 30 GiB free while the guest may still grow 34
	sb := e.join2(t, "ci-1")
	e.pushHW(t, sb, "ci-1", 30*time.Second, func(s *scan.Snapshot) {
		s.Disks = []scan.Disk{{Mount: "/srv/ci/data", FS: "ext4", Size: 234 * gib, Used: 204 * gib, Free: 30 * gib}}
		s.Hardware = &scan.Hardware{GuestDisks: []scan.GuestDisk{{Path: "/srv/ci/data/ci-2.img", Format: "raw", Virtual: 101 * gib, Allocated: 67 * gib, Mount: "/srv/ci/data"}}}
	})
	_, page, _ := e.req(t, "GET", "/api/v1/ui/hosts/ci-1", "", nil)
	if !strings.Contains(page, "/srv/ci/data has 30.0 GiB free, below the 45.7 GiB it would need if its guests filled up") || !strings.Contains(page, "overcommitted") {
		t.Fatal("no overcommit alert with the numbers")
	}
	_, js, _ := e.req(t, "GET", "/api/v1/hosts", "", nil)
	if !strings.Contains(js, "overcommitted:/srv/ci/data") {
		t.Errorf("alert missing from the API: %s", js)
	}
}

// join2 is the token of an already joined host: a rejoin with force rotates it.
func (e *env) join2(t *testing.T, host string) string {
	t.Helper()
	code, body, _ := e.req(t, "POST", "/api/v1/join", "", joinBody(host, enroll, true))
	if code != 201 {
		t.Fatalf("rejoin %s: %d %s", host, code, body)
	}
	var out struct{ Token string }
	json.Unmarshal([]byte(body), &out)
	return out.Token
}
