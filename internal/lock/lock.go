// Package lock serialises silo runs on one host: scan and apply share one
// flock file in the state dir so they never overlap.
package lock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// File is the lock file name inside the state dir.
const File = "silo.lock"

// DefaultWait is how long a run waits for the other one.
const DefaultWait = 2 * time.Minute

// ErrBusy means another run still held the lock when the wait ran out.
var ErrBusy = errors.New("another silo run holds the lock")

type Lock struct{ f *os.File }

// Acquire takes an exclusive flock on dir/silo.lock, retrying every poll
// until wait has passed. The lock is released by Release or when the process
// exits, so a crash never leaves it stuck.
func Acquire(dir string, wait, poll time.Duration) (*Lock, error) {
	return AcquireFile(dir, File, wait, poll)
}

// AcquireFile is Acquire on another file of dir, for work that must not wait for a scan.
func AcquireFile(dir, name string, wait, poll time.Duration) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &Lock{f}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, ErrBusy
		}
		time.Sleep(poll)
	}
}

func (l *Lock) Release() {
	if l != nil && l.f != nil {
		syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
	}
}
