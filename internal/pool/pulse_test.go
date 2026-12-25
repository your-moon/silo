package pool

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/scan"
)

func pulseOf(host string) pulse.Message {
	at := func(min int) time.Time { return now.Add(time.Duration(min) * time.Minute) }
	m := pulse.Message{Host: host}
	m.Live = pulse.Live{Time: now, Facts: load.Facts{Cores: 4, Mem: 1000, CPU: "Test"}, Running: []jobs.Taken{{ID: 8, Time: at(-2), QueueS: 600, QueueSize: 4, PipelineID: 60, ProjectID: 1, Project: "acme/web", RunnerName: "big", Slots: 1}}}
	for i := -14; i <= 0; i++ {
		m.Samples = append(m.Samples, load.Sample{T: at(i).Unix(), S: 60, CPU: 90, PCPU: 55, Mem: 500, Jobs: 1})
	}
	m.Live.Last = &m.Samples[14]
	m.Jobs = []jobs.Job{{ID: 7, Time: at(-2), DurationS: 900, Status: "failed", PipelineID: 59, ProjectID: 2, Project: "acme/mobile", RunnerName: "big", Slots: 1, QueueKnown: true}}
	return m
}

func TestAPulseShowsWhatRunsAndWhyItWaited(t *testing.T) {
	s, ts := newServer(t)
	send := func(tok string, m pulse.Message) (int, string) {
		t.Helper()
		b, _ := json.Marshal(m)
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/pulse", strings.NewReader(string(b)))
		req.Header.Set("Authorization", tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, ""
	}
	if code, _ := send("Bearer s3cret", pulseOf("ci-1")); code != 409 {
		t.Fatalf("a host without a scan: %d", code)
	}
	if _, err := os.Stat(filepath.Join(s.Data, "ci-1")); err == nil {
		t.Fatal("a refused pulse left a directory behind")
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, func(s *scan.Snapshot) {
		s.Runner = &scan.RunnerConfig{Concurrent: 1, Runners: []scan.RunnerLimit{{Name: "big", Executor: "shell"}}}
	}))
	for name, c := range map[string]struct {
		tok, host string
		want      int
	}{"no token": {"", "ci-1", 401}, "wrong token": {"Bearer nope", "ci-1", 401}, "a path": {"Bearer s3cret", "../x", 422}, "a reserved name": {"Bearer s3cret", "memo", 422}} {
		if code, _ := send(c.tok, pulseOf(c.host)); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	for range 2 { // each pulse repeats what the last one said
		if code, _ := send("Bearer s3cret", pulseOf("ci-1")); code != 204 {
			t.Fatalf("pulse: %d", code)
		}
	}
	os.Chtimes(filepath.Join(s.Data, "ci-1", pulse.LiveFile), now, now) // the server's clock is faked, the file's is not

	ask := func(path string, v any) {
		t.Helper()
		code, body := get(t, ts, path)
		if err := json.Unmarshal([]byte(body), v); code != 200 || err != nil {
			t.Fatalf("%s: %d %v %.200s", path, code, err, body)
		}
	}
	var sv struct {
		Servers []struct {
			Fresh   bool
			Cores   int
			Slots   int
			Waiting int
			Now     *struct{ CPU, Mem float64 }
			Running []struct {
				ID   int64
				RunS float64
			}
			Points []struct{ T int64 }
		}
	}
	ask("/api/v1/ui/servers", &sv)
	if x := sv.Servers[0]; !x.Fresh || x.Cores != 4 || x.Slots != 1 || x.Waiting != 3 || x.Now == nil || x.Now.Mem != 50 || len(x.Running) != 1 || x.Running[0].RunS != 120 || len(x.Points) != 15 {
		t.Fatalf("%+v", x)
	}
	var pg struct {
		Changes []struct {
			Pipelines []struct {
				ID      int64
				Running bool
			}
		}
	}
	ask("/api/v1/ui/pipelines", &pg)
	if len(pg.Changes) != 2 || pg.Changes[0].Pipelines[0].ID != 60 || !pg.Changes[0].Pipelines[0].Running || pg.Changes[1].Pipelines[0].Running {
		t.Fatalf("what runs comes first: %+v", pg)
	}
	var d struct {
		Waits []struct {
			Why     string
			Holders []struct {
				ID    int64
				HeldS float64
			}
		}
		Ran []struct {
			JobID int64
			PCPU  float64
		}
		Servers []struct{ Points []struct{ T int64 } }
	}
	ask("/api/v1/ui/pipelines/60", &d)
	if len(d.Waits) != 1 || d.Waits[0].Why != "ci-1 runs 1 job at a time and it was taken." || len(d.Waits[0].Holders) != 1 || d.Waits[0].Holders[0].ID != 7 || d.Waits[0].Holders[0].HeldS != 600 {
		t.Fatalf("%+v", d)
	}
	if len(d.Ran) != 1 || d.Ran[0].PCPU != 55 || len(d.Servers) != 1 || len(d.Servers[0].Points) == 0 {
		t.Errorf("%+v", d)
	}
	if code, _ := get(t, ts, "/api/v1/ui/pipelines/61"); code != 404 {
		t.Errorf("an unknown pipeline: %d", code)
	}

	// A host that went quiet: what ran then may have ended long ago.
	old := now.Add(-10 * time.Minute)
	os.Chtimes(filepath.Join(s.Data, "ci-1", pulse.LiveFile), old, old)
	s.gen.Add(1)
	ask("/api/v1/ui/servers", &sv)
	if x := sv.Servers[0]; x.Fresh || len(x.Running) != 0 {
		t.Errorf("a stale pulse still claims to run jobs: %+v", x)
	}
}

func TestSendPulseGoesToItsOwnAddress(t *testing.T) {
	_, ts := newServer(t)
	c := &push.Client{URL: ts.URL, Token: "s3cret"}
	err := c.SendPulse(t.Context(), pulseOf("ci-9"))
	var no *push.Refused
	if fmt.Sprintf("%T", err) != fmt.Sprintf("%T", no) || !strings.Contains(err.Error(), "no scan of this host yet") {
		t.Fatalf("%v", err)
	}
}

func TestAHostsTokenPulsesOnlyForItself(t *testing.T) {
	e := newEnv(t)
	tok := e.join(t, "ci-1")
	e.join(t, "ci-2")
	for host, want := range map[string]int{"ci-1": 409, "ci-2": 403} { // 409: it may, once it has been scanned
		b, _ := json.Marshal(pulseOf(host))
		if code, body, _ := e.req(t, "POST", "/api/v1/pulse", "Bearer "+tok, b); code != want {
			t.Errorf("%s: %d %s, want %d", host, code, body, want)
		}
	}
}

func TestThePulsesDatabaseStatusWinsWhenItIsFresher(t *testing.T) {
	s, _ := newServer(t)
	dir := filepath.Join(s.Data, "ci-1")
	db := func(age time.Duration, hits int) *scan.DBStatus {
		return &scan.DBStatus{Time: now.Add(-age), Running: true, Hits: hits}
	}
	for _, c := range []struct {
		name        string
		snap, pulse *scan.DBStatus
		want        int // Hits of the status in use, -1 = none
	}{
		{"fresher", db(12*time.Minute, 1), db(time.Minute, 2), 2},
		{"older, the scan came after it", db(time.Minute, 1), db(12*time.Minute, 2), 1},
		{"the same", db(time.Minute, 1), db(time.Minute, 2), 1},
		{"from an older agent", db(12*time.Minute, 1), nil, 1},
		{"the daemon started after the scan", nil, db(time.Minute, 2), 2},
		{"no daemon", nil, nil, -1},
	} {
		if err := pulse.Save(dir, pulse.Live{Time: now, DB: c.pulse}); err != nil {
			t.Fatal(err)
		}
		sn := &scan.Snapshot{Host: "ci-1", Time: now.Add(-12 * time.Minute), DB: c.snap}
		got := -1
		h := s.ciData("ci-1", sn)
		if h.Snap.DB != nil {
			got = h.Snap.DB.Hits
		}
		if got != c.want || !h.Snap.Time.Equal(sn.Time) {
			t.Errorf("%s: hits %d, want %d", c.name, got, c.want)
		}
		if sn.DB != c.snap {
			t.Errorf("%s: the stored snapshot was changed", c.name)
		}
	}
	if h := s.ciData("ci-1", nil); h.Snap != nil {
		t.Error("a host without a snapshot got one")
	}
}

// Over HTTP: ten minutes after a scan the page is calm while the daemon reports, and red once the pulses say it stopped.
func TestTheCachesPageFollowsThePulsesDatabaseStatus(t *testing.T) {
	s, ts := newServer(t)
	clock := now.Add(-12 * time.Minute)
	s.Now = func() time.Time { return clock }
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", 12*time.Minute, func(sn *scan.Snapshot) {
		sn.DB = &scan.DBStatus{Time: now.Add(-12*time.Minute - 20*time.Second), Running: true}
	}))
	clock = now
	bad := func() bool {
		t.Helper()
		var pg struct{ DBs []struct{ Bad bool } }
		code, body := get(t, ts, "/api/v1/ui/caches")
		if err := json.Unmarshal([]byte(body), &pg); code != 200 || err != nil || len(pg.DBs) != 1 {
			t.Fatalf("%d %v %.300s", code, err, body)
		}
		return pg.DBs[0].Bad
	}
	if bad() {
		t.Error("the status is as old as the scan, not the daemon silent")
	}
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{time.Minute, false}, {8 * time.Minute, true}} {
		m := pulseOf("ci-1")
		m.Live.DB = &scan.DBStatus{Time: now.Add(-c.age), Running: true}
		b, _ := json.Marshal(m)
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/pulse", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer s3cret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 204 {
			t.Fatalf("%v %v", resp, err)
		}
		resp.Body.Close()
		os.Chtimes(filepath.Join(s.Data, "ci-1", pulse.LiveFile), now, now) // the server's clock is faked, the file's is not
		if got := bad(); got != c.want {
			t.Errorf("status %s old: bad %v", c.age, got)
		}
	}
}
