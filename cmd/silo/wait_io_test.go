package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/pool"
)

func TestWaitIOImmediatePass(t *testing.T) {
	var errBuf bytes.Buffer
	calls := 0
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		calls++
		return 5, 2, true
	}, waitIOOpts{threshold: 20, metric: "full", timeout: time.Second, poll: 10 * time.Millisecond}, &errBuf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("want 1 read, got %d", calls)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected silent pass, got %q", errBuf.String())
	}
}

func TestWaitIOMissingPSI(t *testing.T) {
	var errBuf bytes.Buffer
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		return 99, 99, false
	}, waitIOOpts{threshold: 10, metric: "full", timeout: time.Second, poll: 10 * time.Millisecond}, &errBuf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected silent pass when PSI unavailable, got %q", errBuf.String())
	}
}

func TestWaitIOWaitsUntilBelowThreshold(t *testing.T) {
	var errBuf bytes.Buffer
	vals := []float64{35, 25, 19.5}
	i := 0
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		v := vals[i]
		if i < len(vals)-1 {
			i++
		}
		return 1, v, true
	}, waitIOOpts{threshold: 20, metric: "full", timeout: time.Second, poll: 5 * time.Millisecond}, &errBuf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	out := errBuf.String()
	if !strings.Contains(out, "waiting") || !strings.Contains(out, "resumed") {
		t.Fatalf("expected wait and resume log, got %q", out)
	}
}

func TestWaitIOTimeoutFailOpen(t *testing.T) {
	var errBuf bytes.Buffer
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		return 80, 80, true
	}, waitIOOpts{threshold: 20, metric: "full", timeout: 30 * time.Millisecond, poll: 10 * time.Millisecond}, &errBuf)
	if err != nil {
		t.Fatalf("timeout must fail open, got error: %v", err)
	}
	if !strings.Contains(errBuf.String(), "timeout reached") {
		t.Fatalf("expected timeout message, got %q", errBuf.String())
	}
}

func TestWaitIOMetricSelection(t *testing.T) {
	var errBuf bytes.Buffer
	// some is high (40), full is low (5): gating on "some" should wait, gating on "full" should pass immediately.
	calls := 0
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		calls++
		if calls >= 2 {
			return 10, 5, true
		}
		return 40, 5, true
	}, waitIOOpts{threshold: 20, metric: "some", timeout: time.Second, poll: 5 * time.Millisecond}, &errBuf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 2 {
		t.Fatalf("want 2 calls gating on some, got %d", calls)
	}
	if !strings.Contains(errBuf.String(), "io.some.avg10=40.00") {
		t.Fatalf("expected io.some log, got %q", errBuf.String())
	}
}

func TestWaitIOInvalidMetric(t *testing.T) {
	err := waitIO(context.Background(), func() (some, full float64, ok bool) {
		return 0, 0, true
	}, waitIOOpts{threshold: 20, metric: "bogus", timeout: time.Second, poll: 5 * time.Millisecond}, nil)
	if err == nil {
		t.Fatal("expected error for invalid metric")
	}
}

// seq answers with each value in turn and then keeps giving the last one.
func seq(vals ...float64) func() (float64, bool) {
	i := 0
	return func() (float64, bool) {
		v := vals[min(i, len(vals)-1)]
		i++
		return v, true
	}
}

func TestWaitIOWaitsForEveryEnabledPressure(t *testing.T) {
	idle := func() (some, full float64, ok bool) { return 1, 1, true }
	gone := func() (float64, bool) { return 99, false }
	unused := func() (float64, bool) { t.Error("a gate that is off was read"); return 0, false }
	for _, c := range []struct {
		name           string
		maxCPU, maxMem float64
		cpu, mem       func() (float64, bool)
		want, not      []string // in the log; nil want = silent
	}{
		{"both off", 0, 0, unused, unused, nil, nil},
		{"both low", 50, 10, seq(49.9), seq(9), nil, nil},
		{"cpu high", 50, 0, seq(80, 20), unused, []string{"cpu.some.avg10=80.00 >= 50.00; waiting", "resumed", "cpu.some.avg10=20.00"}, []string{"memory", "io.full.avg10=1.00 >="}},
		{"at the limit waits", 50, 0, seq(50, 20), unused, []string{"waiting", "resumed"}, nil},
		{"memory high", 0, 10, unused, seq(30, 2), []string{"memory.some.avg10=30.00 >= 10.00; waiting", "resumed"}, []string{"cpu"}},
		{"never low in the same reading", 50, 10, seq(80, 20, 80, 20), seq(2, 30, 2, 2), []string{"resumed", "cpu.some.avg10=20.00, memory.some.avg10=2.00"}, []string{"timeout"}},
		{"memory stays high", 50, 10, seq(80, 20), seq(30), []string{"timeout reached", "(last memory.some.avg10=30.00); proceeding"}, []string{"resumed"}},
		{"not on this kernel", 50, 10, gone, gone, nil, nil},
	} {
		var buf bytes.Buffer
		err := waitIO(context.Background(), idle, waitIOOpts{threshold: 20, metric: "full", timeout: 200 * time.Millisecond, poll: 2 * time.Millisecond,
			maxCPU: c.maxCPU, maxMem: c.maxMem, readCPU: c.cpu, readMem: c.mem}, &buf)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.want == nil && buf.Len() != 0 {
			t.Errorf("%s: not silent: %q", c.name, buf.String())
		}
		for _, w := range c.want {
			if !strings.Contains(buf.String(), w) {
				t.Errorf("%s: no %q in %q", c.name, w, buf.String())
			}
		}
		for _, w := range c.not {
			if strings.Contains(buf.String(), w) {
				t.Errorf("%s: %q in %q", c.name, w, buf.String())
			}
		}
	}
}

func TestWaitIORejectsNegativeLimits(t *testing.T) {
	read := func() (some, full float64, ok bool) { return 0, 0, true }
	for flag, o := range map[string]waitIOOpts{"--max-cpu-psi": {metric: "full", maxCPU: -1}, "--max-mem-psi": {metric: "full", maxMem: -1}, "--threshold": {metric: "full", threshold: -1}} {
		if err := waitIO(context.Background(), read, o, nil); err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("%s: %v", flag, err)
		}
	}
}

func TestParseSomePSI(t *testing.T) {
	const some = "some avg10=12.50 avg60=3.00 avg300=1.00 total=9\n"
	for text, want := range map[string]float64{some: 12.5 /* the CPU's file before Linux 5.13 */, some + "full avg10=7.00 avg60=0.00 avg300=0.00 total=1\n": 12.5} {
		if v, ok := parseSomePSI(text); !ok || v != want {
			t.Errorf("%q: %v %v", text, v, ok)
		}
	}
	for _, text := range []string{"", "garbage", "full avg10=7.00\n", "some avg10=x\n", "some avg60=1\n"} {
		if v, ok := parseSomePSI(text); ok {
			t.Errorf("%q: read as %v", text, v)
		}
	}
	if _, ok := readSomePSI("/does/not/exist")(); ok {
		t.Error("a missing file was read")
	}
}

func TestWaitIOPeers(t *testing.T) {
	type hp = pool.HostPressure
	at := func(ps ...hp) []pool.PressureResponse {
		var out []pool.PressureResponse
		for _, p := range ps {
			out = append(out, pool.PressureResponse{Hosts: map[string]hp{"ci-2": p, "ci-3": {}, "ci-4": {CPUPSI: 99, IOPSI: 99, MemPSI: 99}}})
		}
		return out
	}
	for _, c := range []struct {
		name  string
		local float64
		peers []string
		polls []pool.PressureResponse
		err   error
		want  []string // in the log; nil want = silent
		not   []string
	}{
		{"idle", 1, []string{"ci-2", "ci-3"}, at(hp{CPUPSI: 49, IOPSI: 19, MemPSI: 9}), nil, nil, nil},
		{"others do not count", 1, []string{"ci-3"}, at(hp{}), nil, nil, nil},
		{"cpu, then free", 1, []string{"ci-3", "ci-2"}, at(hp{CPUPSI: 78}, hp{CPUPSI: 78}, hp{CPUPSI: 12.5}), nil, []string{"waiting on ci-2 cpu_psi=78%", "resumed", "ci-2 cpu_psi=12.5%"}, []string{"timeout"}},
		{"io", 1, []string{"ci-2"}, at(hp{IOPSI: 20}, hp{}), nil, []string{"waiting on ci-2 io_psi=20%", "resumed"}, nil},
		{"memory", 1, []string{"ci-2"}, at(hp{MemPSI: 10}, hp{}), nil, []string{"waiting on ci-2 mem_psi=10%", "resumed"}, nil},
		{"stays busy", 1, []string{"ci-2"}, at(hp{CPUPSI: 78}), nil, []string{"timeout reached", "ci-2 cpu_psi=78%); proceeding"}, []string{"resumed"}},
		{"this host is the busier one", 60, []string{"ci-2"}, at(hp{IOPSI: 30}), nil, []string{"io.full.avg10=60.00 >= 20.00; waiting", "timeout"}, []string{"ci-2"}},
		{"at the age limit", 1, []string{"ci-2"}, at(hp{CPUPSI: 78, AgeSeconds: 180}, hp{}), nil, []string{"waiting on ci-2"}, nil},
		{"stale", 1, []string{"ci-2"}, at(hp{CPUPSI: 78, AgeSeconds: 181}), nil, []string{"wait_io_peer_ignored"}, []string{"waiting"}},
		{"unknown", 1, []string{"nope"}, at(hp{CPUPSI: 78}), nil, []string{"wait_io_peer_ignored"}, []string{"waiting"}},
		{"server down", 1, []string{"ci-2"}, at(hp{CPUPSI: 78}), errors.New("down"), []string{"wait_io_peers_unavailable"}, []string{"waiting"}},
	} {
		var buf bytes.Buffer
		i := 0
		err := waitIO(context.Background(), func() (some, full float64, ok bool) { return c.local, c.local, true },
			waitIOOpts{threshold: 20, metric: "full", timeout: 100 * time.Millisecond, poll: 2 * time.Millisecond, maxCPU: 50, maxMem: 10, readCPU: seq(1), readMem: seq(1),
				peers: c.peers, readPeers: func(context.Context) (pool.PressureResponse, error) {
					r := c.polls[min(i, len(c.polls)-1)]
					i++
					return r, c.err
				}}, &buf)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.want == nil && buf.Len() != 0 {
			t.Errorf("%s: not silent: %q", c.name, buf.String())
		}
		for _, w := range c.want {
			if !strings.Contains(buf.String(), w) {
				t.Errorf("%s: no %q in %q", c.name, w, buf.String())
			}
		}
		for _, w := range c.not {
			if strings.Contains(buf.String(), w) {
				t.Errorf("%s: %q in %q", c.name, w, buf.String())
			}
		}
		if n := strings.Count(buf.String(), "wait_io_peer"); n > 1 {
			t.Errorf("%s: said %d times: %q", c.name, n, buf.String())
		}
	}
}

// A kernel without PSI says nothing about this host; the peer still does.
func TestWaitIOPeerWithoutLocalPSI(t *testing.T) {
	var buf bytes.Buffer
	_ = waitIO(context.Background(), func() (some, full float64, ok bool) { return 0, 0, false }, waitIOOpts{threshold: 20, metric: "full",
		peers: []string{"ci-2"}, readPeers: func(context.Context) (pool.PressureResponse, error) {
			return pool.PressureResponse{Hosts: map[string]pool.HostPressure{"ci-2": {IOPSI: 40, CPUPSI: 90}}}, nil
		}}, &buf)
	if !strings.Contains(buf.String(), "waiting on ci-2 io_psi=40%") || strings.Contains(buf.String(), "cpu_psi") {
		t.Errorf("%q", buf.String())
	}
}

func TestPeerReader(t *testing.T) {
	status, body := 200, `{"hosts":{"ci-2":{"cpu_psi":78,"io_psi":3.1,"mem_psi":1,"cpu_pct":42,"age_seconds":18,"fresh":true}}}`
	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/pressure" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		if status == 0 {
			<-stop
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	defer close(stop)
	read := peerReader(ts.URL + "/")
	got, err := read(context.Background())
	if want := (pool.HostPressure{CPUPSI: 78, IOPSI: 3.1, MemPSI: 1, CPUPct: 42, AgeSeconds: 18, Fresh: true}); err != nil || got.Hosts["ci-2"] != want {
		t.Errorf("%+v %v", got, err)
	}
	status = 404 // a server from before this route
	if _, err := read(context.Background()); err == nil {
		t.Error("404 is no answer")
	}
	status, body = 200, "<html>"
	if _, err := read(context.Background()); err == nil {
		t.Error("a page is no answer")
	}
	status = 0
	start := time.Now()
	if _, err := read(context.Background()); err == nil || time.Since(start) > 2*peerTimeout {
		t.Errorf("a server that hangs: %v after %s", err, time.Since(start))
	}
}

func TestWaitIOPeerLogFields(t *testing.T) {
	t.Setenv("CI_JOB_ID", "77")
	opts := waitIOOpts{threshold: 20, metric: "full", peers: []string{"ci-2"}, readPeers: func(context.Context) (pool.PressureResponse, error) {
		return pool.PressureResponse{Hosts: map[string]pool.HostPressure{"ci-2": {IOPSI: 40}}}, nil
	}}
	idle := func() (some, full float64, ok bool) { return 0, 0, true }
	var buf bytes.Buffer
	_ = waitIO(context.Background(), idle, opts, &buf)
	first, _, _ := strings.Cut(buf.String(), "\n")
	var line map[string]any
	if err := json.Unmarshal([]byte(first), &line); err != nil {
		t.Fatalf("%v: %q", err, first)
	}
	for k, want := range map[string]any{"message": "wait_io_peer_pressure", "level": "INFO", "service": "silo", "logger": "wait-io", "request_id": "77",
		"peer": "ci-2", "pressure": "io_psi", "value": 40.0, "limit": 20.0} {
		if line[k] != want {
			t.Errorf("%s = %v, want %v", k, line[k], want)
		}
	}
	opts.quiet = true
	buf.Reset()
	_ = waitIO(context.Background(), idle, opts, &buf)
	if buf.Len() != 0 {
		t.Errorf("--quiet: %q", buf.String())
	}
}
