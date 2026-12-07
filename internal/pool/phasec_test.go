package pool

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

func TestServerRecordsItsOwnReceiveTimeAndIgnoresTheAgents(t *testing.T) {
	s, ts := newServer(t)
	body := snapJSON("h", 20*time.Minute, func(sn *scan.Snapshot) {
		sn.ReceivedAt = now.Add(-100 * time.Hour) // an agent must not be able to set these
		sn.Replayed = true
	})
	if r := post(t, ts, "Bearer s3cret", body); r.StatusCode != 201 {
		t.Fatal(r.StatusCode)
	}
	got, err := (state.Store{Dir: filepath.Join(s.Data, "h")}).ReadNewest()
	if err != nil || !got.ReceivedAt.Equal(now) || got.Replayed {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestOutOfOrderBacklogKeepsLatestAndMarksReplays(t *testing.T) {
	s, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("h", time.Minute, func(sn *scan.Snapshot) { sn.Disks[0].Used = 70 << 30 })) // the live one first
	for i, age := range []time.Duration{3 * time.Hour, 2 * time.Hour} {                                               // then the backlog, oldest first
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/snapshots", strings.NewReader(string(snapJSON("h", age, func(sn *scan.Snapshot) { sn.Disks[0].Used = int64(10+i) << 30 }))))
		req.Header.Set("Authorization", "Bearer s3cret")
		req.Header.Set(push.ReplayHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 201 {
			t.Fatal(err, resp.StatusCode)
		}
	}
	st := state.Store{Dir: filepath.Join(s.Data, "h")}
	if n := len(st.Times()); n != 3 {
		t.Fatalf("%d snapshots stored", n)
	}
	cur, err := st.ReadNewest()
	if err != nil || cur.Disks[0].Used != 70<<30 || cur.Replayed {
		t.Fatalf("a late backlog displaced the latest: %+v %v", cur, err)
	}
	if _, body := get(t, ts, "/api/v1/hosts"); !strings.Contains(body, `"used_bytes":75161927680`) {
		t.Errorf("api shows %s", body)
	}
	old, _ := st.ReadAt(now.Add(-3 * time.Hour))
	if old == nil || !old.Replayed || !old.ReceivedAt.Equal(now) {
		t.Errorf("backlog snapshot not marked: %+v", old)
	}
	// replayed snapshots say nothing about the clock; a live one 20 minutes off does
	if cur.ClockSkew() == 0 || old.ClockSkew() != 0 {
		t.Errorf("skew live %v replayed %v", cur.ClockSkew(), old.ClockSkew())
	}
}

func TestPageFlagsHostClockOffByMoreThanFiveMinutes(t *testing.T) {
	s, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("fast", 0, func(sn *scan.Snapshot) { sn.Time = now.Add(4 * time.Minute) }))
	post(t, ts, "Bearer s3cret", snapJSON("slow", 7*time.Minute, nil))
	_, body := get(t, ts, "/")
	if strings.Contains(body, "clock +4m") {
		t.Error("4 minutes is within tolerance")
	}
	if !strings.Contains(body, "clock -7m0s off the server") {
		t.Errorf("a clock 7 minutes behind must be flagged:\n%s", body)
	}
	_, hp := get(t, ts, "/hosts/slow")
	if !strings.Contains(hp, "off the server") {
		t.Error("host page silent about the clock")
	}
	_ = s
}

func TestDashboardGroupFilterAndSearchWithoutJS(t *testing.T) {
	e := newEnv(t)
	os.WriteFile(e.fleet, []byte("groups:\n  ci: {hosts: [ci-1, ci-2]}\n  edge: {hosts: [edge-1]}\n"), 0o644)
	for _, h := range []string{"ci-1", "ci-2", "edge-1"} {
		e.push(t, "s3cret", h)
	}
	_, page, _ := e.req(t, "GET", "/", "", nil)
	for _, want := range []string{"3 hosts", `<option value="ci"`, `<option value="edge"`, `<form method="get"`} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	_, page, _ = e.req(t, "GET", "/?group=ci", "", nil)
	if !strings.Contains(page, "/hosts/ci-1") || !strings.Contains(page, "/hosts/ci-2") || strings.Contains(page, "/hosts/edge-1") || !strings.Contains(page, "3 hosts, 2 shown") {
		t.Errorf("group=ci:\n%s", page)
	}
	_, page, _ = e.req(t, "GET", "/?group=ci&q=2", "", nil)
	if strings.Contains(page, "/hosts/ci-1") || !strings.Contains(page, "/hosts/ci-2") {
		t.Errorf("group=ci&q=2:\n%s", page)
	}
	_, page, _ = e.req(t, "GET", "/?q=EDGE", "", nil)
	if !strings.Contains(page, "/hosts/edge-1") || strings.Contains(page, "/hosts/ci-1") {
		t.Errorf("q=EDGE:\n%s", page)
	}
}

// hookSink is a webhook receiver that records what it was sent.
type hookSink struct {
	mu   sync.Mutex
	msgs []string
	ts   *httptest.Server
}

func newSink() *hookSink {
	h := &hookSink{}
	h.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct{ Event, Key string }
		json.NewDecoder(r.Body).Decode(&p)
		h.mu.Lock()
		h.msgs = append(h.msgs, r.URL.Path+" "+p.Event+" "+p.Key)
		h.mu.Unlock()
	}))
	return h
}

func (h *hookSink) got() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.msgs, "\n")
}

func TestAlertRoutesSendOnceResolveAndKeepAgentsSilent(t *testing.T) {
	crit, chat := newSink(), newSink()
	defer crit.ts.Close()
	defer chat.ts.Close()
	e := newEnv(t)
	os.WriteFile(e.fleet, []byte(fmt.Sprintf(`
groups:
  ci: {hosts: [ci-1]}
alerts:
  routes:
    - match: {level: crit}
      webhook: %s/pager
    - match: {group: ci}
      webhook: %s/chat
`, crit.ts.URL, chat.ts.URL)), 0o644)
	full := func(h string, pct int64) []byte {
		return snapJSON(h, 0, func(sn *scan.Snapshot) {
			sn.Time = now
			sn.Disks[0].Used, sn.Disks[0].Free = pct<<30, (100-pct)<<30
		})
	}
	push1 := func(h string, pct int64) {
		if code, _, _ := e.req(t, "POST", "/api/v1/snapshots", "Bearer s3cret", full(h, pct)); code != 201 {
			t.Fatal(code)
		}
	}
	round := func() { e.s.Alerts.Round(t.Context()) }
	e.s.Alerts.Sleep = func(time.Duration) {}

	push1("ci-1", 97)
	push1("other", 97)
	round()
	round()
	round()
	if g := crit.got(); strings.Count(g, "firing") != 2 || !strings.Contains(g, "/pager firing ci-1/disk-crit:/") || !strings.Contains(g, "/pager firing other/disk-crit:/") {
		t.Fatalf("pager got:\n%s", g)
	}
	if g := chat.got(); len(strings.Split(g, "\n")) != 1 || !strings.Contains(g, "/chat firing ci-1/disk-crit:/") { // only the ci group's host
		t.Fatalf("chat got:\n%s", g)
	}
	push1("ci-1", 40) // cleared
	round()
	round()
	if g := crit.got(); !strings.Contains(g, "/pager resolved ci-1/disk-crit:/") || strings.Contains(g, "resolved other") {
		t.Fatalf("resolve:\n%s", g)
	}
	push1("ci-1", 97) // back
	round()
	if g := crit.got(); strings.Count(g, "firing ci-1/disk-crit:/") != 2 {
		t.Fatalf("a recurrence after clearing must notify again:\n%s", g)
	}
}

func TestNoRoutesNoWebhooksAndFleetWithoutRoutes(t *testing.T) {
	e := newEnv(t)
	os.WriteFile(e.fleet, []byte("groups: {ci: {hosts: [ci-1]}}\n"), 0o644)
	e.push(t, "s3cret", "ci-1")
	called := false
	e.s.Alerts.Sleep = func(time.Duration) { called = true }
	e.s.Alerts.Round(t.Context())
	if called || len(e.s.Alerts.Failures()) != 0 {
		t.Fatal("work with no route configured")
	}
	if _, err := os.Stat(filepath.Join(e.s.Data, "alerts-state.json")); err != nil {
		t.Errorf("state not written: %v", err)
	}
	// the state file may hold webhook URLs with secrets: owner only
	if fi, _ := os.Stat(filepath.Join(e.s.Data, "alerts-state.json")); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestPageShowsWebhookFailureWithoutTheSecret(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	e := newEnv(t)
	os.WriteFile(e.fleet, []byte(fmt.Sprintf("alerts: {routes: [{webhook: %s/hooks/secret-token-123}]}\n", bad.URL)), 0o644)
	e.s.Alerts.Sleep = func(time.Duration) {}
	e.req(t, "POST", "/api/v1/snapshots", "Bearer s3cret", snapJSON("h", 0, func(sn *scan.Snapshot) { sn.Time = now; sn.Disks[0].Used, sn.Disks[0].Free = 97<<30, 3<<30 }))
	e.s.Alerts.Round(t.Context())
	_, page, _ := e.req(t, "GET", "/", "", nil)
	if !strings.Contains(page, "alert webhook "+bad.URL+" did not take its firing message") || strings.Contains(page, "secret-token-123") {
		t.Fatalf("failure not shown, or the secret leaked:\n%s", page)
	}
}

// 50 hosts, each with a realistic store (a scan every 15 minutes for 2 days,
// hourly for 8 more), must render the fleet page in under 200 ms of server time.
func TestFleetPageRendersFiftyHostsUnder200ms(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 50 stores")
	}
	if raceEnabled {
		t.Skip("a timing budget: the race detector makes every step several times slower")
	}
	cfg := config.Default()
	s := New(t.TempDir(), "s3cret", cfg)
	s.Now = func() time.Time { return now }
	for h := 0; h < 50; h++ {
		dir := filepath.Join(s.Data, fmt.Sprintf("host-%02d", h))
		for i := 0; i < 48*4+8*24; i++ {
			var at time.Time
			if i < 48*4 {
				at = now.Add(-time.Duration(i) * 15 * time.Minute)
			} else {
				at = now.Add(-48*time.Hour - time.Duration(i-48*4)*time.Hour)
			}
			used := int64(30+h%60)<<30 + int64(h)*int64(i%7)<<20 - int64(i)<<24
			var items []scan.Item
			for k := 0; k < 40; k++ {
				items = append(items, scan.Item{ID: fmt.Sprintf("dir:/c/%d", k), Name: fmt.Sprintf("c%d", k), Kind: scan.KindDir, Owner: fmt.Sprintf("p%d", k%8), Size: int64(k+1) << 28, Mount: "/", Path: fmt.Sprintf("/c/%d", k), LastUsed: at.Add(-time.Duration(k) * time.Hour)})
			}
			sn := &scan.Snapshot{SchemaVersion: 1, Host: fmt.Sprintf("host-%02d", h), Time: at, ReceivedAt: at,
				Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 100 << 30, Used: used, Free: 100<<30 - used}, {Mount: "/data", FS: "xfs", Size: 500 << 30, Used: 200 << 30, Free: 300 << 30}},
				Items: items, Agent: &scan.Agent{Version: "v1", Mode: "auto"}}
			writeFast(t, dir, sn)
		}
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	t0 := time.Now()
	code, body := get(t, ts, "/")
	cold := time.Since(t0)
	if code != 200 || !strings.Contains(body, "50 hosts") {
		t.Fatalf("%d %.300s", code, body)
	}
	var worst time.Duration
	for i := 0; i < 5; i++ {
		t0 = time.Now()
		get(t, ts, "/")
		if d := time.Since(t0); d > worst {
			worst = d
		}
	}
	// one host just pushed: only it is re-read
	s.invalidate("host-07")
	t0 = time.Now()
	get(t, ts, "/")
	afterPush := time.Since(t0)
	// ten seconds later the view is rebuilt from the cached stores (ages move with the clock)
	s.Now = func() time.Time { return now.Add(15 * time.Second) }
	t0 = time.Now()
	get(t, ts, "/")
	rebuilt := time.Since(t0)
	t.Logf("fleet page, 50 hosts x %d snapshots: cold (first view after start) %v, repeat view %v, view rebuilt after 10 s %v, after one host pushed %v", 48*4+8*24, cold, worst, rebuilt, afterPush)
	if worst > 200*time.Millisecond || afterPush > 200*time.Millisecond || rebuilt > 200*time.Millisecond {
		t.Fatalf("repeat %v, rebuilt %v, after a push %v: want < 200ms", worst, rebuilt, afterPush)
	}
}

// writeFast stores a snapshot the way state.Save does, without its fsyncs (19 000 files).
func writeFast(t *testing.T, dir string, sn *scan.Snapshot) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	b, _ := json.Marshal(sn)
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	w.Write(b)
	w.Close()
	name := "scan-" + sn.Time.UTC().Format("20060102T150405Z") + ".json.gz"
	if err := os.WriteFile(filepath.Join(dir, name), z.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jobPayload(ids ...int64) func(*scan.Snapshot) {
	return func(s *scan.Snapshot) {
		for _, id := range ids {
			s.Jobs = append(s.Jobs, jobs.Job{ID: id, Time: now.Add(-time.Hour), Project: "acme/lint-bot", ProjectID: 201, Status: "success", DurationS: 7.57, Runner: "r-ci-1"})
		}
	}
}

// The server keeps one record of a host's jobs, keyed by job id: a replayed snapshot adds nothing, and the
// stored snapshot itself does not carry the jobs again.
func TestPushedJobsAreRecordedOncePerJobID(t *testing.T) {
	s, ts := newServer(t)
	for i, ids := range [][]int64{{1, 2}, {2, 3}, {1, 2, 3}} {
		if r := post(t, ts, "Bearer s3cret", snapJSON("ci-2", time.Duration(3-i)*time.Minute, jobPayload(ids...))); r.StatusCode != 201 {
			t.Fatalf("push %d: %d", i, r.StatusCode)
		}
	}
	got, err := jobs.Store{Dir: filepath.Join(s.Data, "ci-2")}.Load()
	if err != nil || len(got) != 3 {
		t.Fatalf("record %+v %v: want jobs 1,2,3 once each", got, err)
	}
	l, _ := s.loaded("ci-2")
	if len(l.Cur.Jobs) != 0 {
		t.Errorf("stored snapshot still carries %d jobs", len(l.Cur.Jobs))
	}
	if n := len(s.jobsOf("ci-2")); n != 3 {
		t.Errorf("jobsOf %d", n)
	}
}

func TestPushedJobsAreSanityChecked(t *testing.T) {
	s, ts := newServer(t)
	bad := func(sn *scan.Snapshot) {
		sn.Jobs = []jobs.Job{{ID: 0, Time: now}, {ID: 5, Time: now.Add(time.Hour)}, {ID: 6, Time: now, DurationS: -1}, {ID: 7, Time: now.Add(-time.Minute), DurationS: 3}}
	}
	if r := post(t, ts, "Bearer s3cret", snapJSON("h", time.Minute, bad)); r.StatusCode != 201 {
		t.Fatal(r.StatusCode)
	}
	got, _ := jobs.Store{Dir: filepath.Join(s.Data, "h")}.Load()
	if len(got) != 1 || got[0].ID != 7 {
		t.Fatalf("%+v", got)
	}
}

// The fleet page shows the CI section from pushed snapshots and jobs.
func TestFleetPageShowsJobTimesPerProjectAndHost(t *testing.T) {
	_, ts := newServer(t)
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, jobPayload(1, 2, 3)))
	post(t, ts, "Bearer s3cret", snapJSON("ci-2", time.Minute, func(s *scan.Snapshot) {
		jobPayload(4)(s)
		s.JobsNote = "journal not readable by this user (needs group systemd-journal)"
	}))
	code, body := get(t, ts, "/")
	if code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{"CI speed", "acme/lint-bot", "3 jobs, p50 8 s, p90 8 s", "1 jobs", "Runner tokens", "r-ci-1", "systemd-journal"} {
		if !strings.Contains(body, want) {
			t.Errorf("fleet page lacks %q", want)
		}
	}
}
