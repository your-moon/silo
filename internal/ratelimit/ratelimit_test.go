package ratelimit

import (
	"net/http/httptest"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func TestAllowCountsPerKeyAndForgetsAfterTheWindow(t *testing.T) {
	l := &Keyed{N: 2, Window: time.Minute}
	if !l.Allow("a", t0) || !l.Allow("a", t0) || l.Allow("a", t0) {
		t.Fatal("two events per window for a")
	}
	if !l.Allow("b", t0) {
		t.Fatal("b is counted on its own")
	}
	if !l.Allow("a", t0.Add(61*time.Second)) {
		t.Fatal("a window later a is free again")
	}
}

func TestBlockedCountsNothingUntilAdd(t *testing.T) {
	l := &Keyed{N: 2, Window: time.Minute}
	for i := 0; i < 5; i++ {
		if l.Blocked("a", t0) {
			t.Fatal("Blocked must not count")
		}
	}
	l.Add("a", t0)
	l.Add("a", t0)
	if !l.Blocked("a", t0) || l.Blocked("b", t0) || l.Blocked("a", t0.Add(2*time.Minute)) {
		t.Fatal("blocked after N adds, only for that key, only inside the window")
	}
}

func TestTableIsBounded(t *testing.T) {
	l := &Keyed{N: 1, Window: time.Minute}
	for i := 0; i < maxKeys+500; i++ {
		l.Add(string(rune('a'+i%26))+time.Duration(i).String(), t0)
	}
	if len(l.at) > maxKeys+1 {
		t.Fatalf("table grew to %d", len(l.at))
	}
}

func TestAddrDropsThePortAndIgnoresForwardingHeaders(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:4444"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := Addr(r); got != "203.0.113.9" {
		t.Fatalf("Addr %q", got)
	}
}
