package lock

import (
	"errors"
	"testing"
	"time"
)

func TestSecondAcquireWaitsThenReportsBusy(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(dir, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	b, err := Acquire(dir, 300*time.Millisecond, 10*time.Millisecond)
	if !errors.Is(err, ErrBusy) || b != nil {
		t.Fatalf("second acquire: %v %v", b, err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("gave up after %v, must wait the full period", waited)
	}
	a.Release()
	c, err := Acquire(dir, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	c.Release()
}

func TestWaiterGetsTheLockWhenHolderReleases(t *testing.T) {
	dir := t.TempDir()
	a, _ := Acquire(dir, time.Second, 10*time.Millisecond)
	go func() { time.Sleep(100 * time.Millisecond); a.Release() }()
	b, err := Acquire(dir, 2*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("waiter must get the lock once released: %v", err)
	}
	b.Release()
}
