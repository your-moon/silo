package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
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
