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
