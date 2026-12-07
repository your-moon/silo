package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// LastCheckFile is written by every `silo apply --yes` run (the 5-minute timer, fast path included) in the
// state dir and attached to the next snapshot, so the page can say "last check 14:05: all disks above
// reserve" even when no eviction was needed.
const LastCheckFile = "last-check.json"

// Results of a check.
const (
	CheckOK      = "ok"      // every disk above its reserve, nothing to do
	CheckEvicted = "evicted" // something was below its reserve and the run acted
	CheckBelow   = "below"   // a disk was below its reserve and the plan had nothing apply may evict
	CheckObserve = "observe" // observe mode: planned, deleted nothing
	CheckPaused  = "paused"  // mode paused: exited at once
	CheckError   = "error"   // the run could not finish
)

// DiskCheck is one disk at the time of the check: free space against what it keeps.
type DiskCheck struct {
	Mount string `json:"mount"`
	Free  int64  `json:"free"`
	Keep  int64  `json:"keep"`
}

// LastCheck is the outcome of the most recent apply run, whether or not it deleted anything.
type LastCheck struct {
	Time   time.Time   `json:"time"`
	Result string      `json:"result"`
	Detail string      `json:"detail,omitempty"` // one line: what was done, or the error
	Disks  []DiskCheck `json:"disks,omitempty"`
}

// WriteLastCheck replaces dir/last-check.json atomically.
func WriteLastCheck(dir string, lc LastCheck) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(lc)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".last-check-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, LastCheckFile))
}

// ReadLastCheck returns nil when there is none or it cannot be read.
func ReadLastCheck(dir string) *LastCheck {
	b, err := os.ReadFile(filepath.Join(dir, LastCheckFile))
	if err != nil {
		return nil
	}
	var lc LastCheck
	if json.Unmarshal(b, &lc) != nil || lc.Time.IsZero() {
		return nil
	}
	return &lc
}

// CheckDisks turns a disk list and the keep of each mount into the record's rows.
func CheckDisks(disks []Disk, keep func(Disk) int64) []DiskCheck {
	out := make([]DiskCheck, 0, len(disks))
	for _, d := range disks {
		out = append(out, DiskCheck{Mount: d.Mount, Free: d.Free, Keep: keep(d)})
	}
	return out
}
