package jobs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/lock"
)

const (
	// Retention is how long Silo keeps a job. The runner's journal may not survive a reboot, so this copy is the record.
	Retention = 30 * 24 * time.Hour
	// FirstRead is how far back the very first read goes.
	FirstRead = 7 * 24 * time.Hour

	StoreFile  = "jobs.json.gz"
	CursorFile = "journal.cursor"
	OpenFile   = "jobs.open.json" // jobs taken and not finished at the last read
	// PendingFile holds the jobs no saved snapshot carries yet: the pulse reads the journal more often than the scan.
	PendingFile = "jobs.pending.json"
	lockFile    = "jobs.lock"
	lockWait    = 20 * time.Second
)

// Store is a directory's job record: jobs.json.gz and, on a host that reads a journal, journal.cursor.
type Store struct{ Dir string }

// Load returns the jobs on record, oldest first. A missing file is an empty record.
func (s Store) Load() ([]Job, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, StoreFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var js []Job
	if err := json.Unmarshal(raw, &js); err != nil {
		return nil, err
	}
	return js, nil
}

// Merge adds fresh to old, once per job id (the newer record wins, so a replayed snapshot changes nothing),
// drops what is older than Retention at now, and returns the result oldest first with the number of ids that
// were new.
func Merge(old, fresh []Job, now time.Time) (merged []Job, added int) {
	byID := make(map[int64]Job, len(old)+len(fresh))
	for _, j := range old {
		byID[j.ID] = j
	}
	for _, j := range fresh {
		if _, seen := byID[j.ID]; !seen {
			added++
		}
		byID[j.ID] = j
	}
	for _, j := range byID {
		if now.Sub(j.Time) <= Retention {
			merged = append(merged, j)
		}
	}
	sort.Slice(merged, func(i, k int) bool {
		if !merged[i].Time.Equal(merged[k].Time) {
			return merged[i].Time.Before(merged[k].Time)
		}
		return merged[i].ID < merged[k].ID
	})
	return merged, added
}

// Add merges fresh into the record on disk and returns how many ids were new.
func (s Store) Add(fresh []Job, now time.Time) (int, error) {
	if len(fresh) == 0 {
		return 0, nil // nothing to record: leave no file behind for a host that never ran a job
	}
	old, err := s.Load()
	if err != nil {
		return 0, err
	}
	on := make(map[int64]Job, len(old))
	for _, j := range old {
		on[j.ID] = j
	}
	same := true // a pulse repeats its jobs until a scan has carried them
	for _, j := range fresh {
		same = same && on[j.ID] == j
	}
	merged, added := Merge(old, fresh, now)
	if same && len(merged) == len(old) {
		return 0, nil
	}
	return added, s.save(merged)
}

func (s Store) save(js []Job) error {
	if js == nil {
		js = []Job{}
	}
	raw, err := json.Marshal(js)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(raw)
	if err := zw.Close(); err != nil {
		return err
	}
	return writeAtomic(s.Dir, StoreFile, buf.Bytes())
}

// Cursor is the journal position after the last entry read ("" before the first read).
func (s Store) Cursor() string {
	b, err := os.ReadFile(filepath.Join(s.Dir, CursorFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// SetCursor saves the journal position.
func (s Store) SetCursor(c string) error {
	if c == "" {
		return nil
	}
	return writeAtomic(s.Dir, CursorFile, []byte(c+"\n"))
}

// loadOpen reads the jobs that were running at the last read. Losing the file loses their wait, nothing else.
func (s Store) loadOpen(now time.Time) map[int64]Taken {
	open := map[int64]Taken{}
	b, err := os.ReadFile(filepath.Join(s.Dir, OpenFile))
	if err != nil {
		return open
	}
	var ts []Taken
	if json.Unmarshal(b, &ts) != nil {
		return open
	}
	for _, t := range ts {
		if now.Sub(t.Time) < maxOpen {
			open[t.ID] = t
		}
	}
	return open
}

// maxOpen is how long a job may run before Silo stops expecting its end: a runner that was killed never logs one.
const maxOpen = 48 * time.Hour

func (s Store) saveOpen(open map[int64]Taken) error {
	ts := make([]Taken, 0, len(open))
	for _, t := range open {
		ts = append(ts, t)
	}
	if len(ts) == 0 {
		if err := os.Remove(filepath.Join(s.Dir, OpenFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Slice(ts, func(i, k int) bool { return ts[i].ID < ts[k].ID })
	b, err := json.Marshal(ts)
	if err != nil {
		return err
	}
	return writeAtomic(s.Dir, OpenFile, b)
}

func writeAtomic(dir, name string, b []byte) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".jobs-*.tmp")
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
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// Source starts one journal read: the journal's JSON lines and its stderr. Tests fake it.
type Source func(ctx context.Context, args []string) (stdout []byte, stderr string, err error)

// Journalctl is the real Source.
func Journalctl(ctx context.Context, args []string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), errb.String(), err
}

// Result of one Collect.
type Result struct {
	New     []Job   // jobs not on record before this read, or on record without their wait
	Pending []Job   // jobs no saved snapshot carries yet: New and those of earlier reads (see Delivered)
	Running []Taken // jobs taken and not finished, oldest first
	Note    string  // why nothing could be read ("" when the journal was read)
}

// Collect reads the runner journal after the saved cursor, records the jobs in the store (retention
// applied), advances the cursor and returns the jobs that were new. Jobs are saved before the cursor moves,
// and are keyed by id, so a read that dies halfway never loses a job and never counts one twice.
// A host without gitlab-runner logs nothing and gets an empty result without a note.
func (s Store) Collect(ctx context.Context, src Source, now time.Time) (Result, error) {
	if src == nil {
		src = Journalctl
	}
	lk, err := lock.AcquireFile(s.Dir, lockFile, lockWait, 100*time.Millisecond)
	if err != nil {
		return Result{}, err
	}
	defer lk.Release()
	cur := s.Cursor()
	stdout, stderr, err := src(ctx, Args(cur, FirstRead))
	if nerr := CheckStderr(stderr); nerr != nil {
		return Result{Note: nerr.Error()}, nil
	}
	if err != nil {
		var ee *exec.ExitError
		switch {
		case errors.Is(err, exec.ErrNotFound):
			return Result{Note: "journalctl not found: no job durations on this host"}, nil
		case errors.As(err, &ee):
			return Result{Note: "journalctl failed: " + firstLine(stderr)}, nil
		}
		return Result{Note: "journalctl: " + err.Error()}, nil
	}
	if len(bytes.TrimSpace(stdout)) == 0 {
		// Nothing new, or nothing this user may see: with -o json journalctl does not say which, without it it does.
		if _, hint, _ := src(ctx, []string{"-u", "gitlab-runner", "-n", "1", "--no-pager"}); CheckStderr(hint) != nil {
			return Result{Note: ErrUnreadable.Error()}, nil
		}
	}
	open := s.loadOpen(now)
	found, next, perr := ParseJournal(bytes.NewReader(stdout), open)
	if perr != nil {
		return Result{Note: "journal output unreadable: " + perr.Error()}, nil
	}
	old, err := s.Load()
	if err != nil {
		return Result{}, err
	}
	var fresh []Job
	have := make(map[int64]Job, len(old))
	for _, j := range old {
		have[j.ID] = j
	}
	for _, j := range found {
		// A job recorded by a version that did not read the wait gets it when the journal is read again.
		if on, ok := have[j.ID]; !ok || j.QueueKnown && !on.QueueKnown || j.Slots > 0 && on.Slots == 0 {
			have[j.ID] = j
			fresh = append(fresh, j)
		}
	}
	// A pulse reads every minute: the record is written only when it changed.
	if merged, _ := Merge(old, fresh, now); len(fresh) > 0 || len(merged) != len(old) || old == nil {
		if err := s.save(merged); err != nil {
			return Result{}, err
		}
	}
	if err := s.saveOpen(open); err != nil {
		return Result{}, err
	}
	pending, _ := Merge(s.pending(), fresh, now)
	if err := s.savePending(pending); err != nil {
		return Result{}, err
	}
	if err := s.SetCursor(next); err != nil {
		return Result{}, err
	}
	res := Result{New: fresh, Pending: pending}
	for _, t := range open {
		res.Running = append(res.Running, t)
	}
	sort.Slice(res.Running, func(i, k int) bool { return res.Running[i].Time.Before(res.Running[k].Time) })
	return res, nil
}

func (s Store) pending() []Job {
	var js []Job
	if b, err := os.ReadFile(filepath.Join(s.Dir, PendingFile)); err != nil || json.Unmarshal(b, &js) != nil {
		return nil
	}
	return js
}

func (s Store) savePending(js []Job) error {
	if len(js) == 0 {
		if err := os.Remove(filepath.Join(s.Dir, PendingFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(js)
	if err != nil {
		return err
	}
	return writeAtomic(s.Dir, PendingFile, b)
}

// Delivered forgets the pending jobs that a saved snapshot now carries.
func (s Store) Delivered(js []Job) error {
	if len(js) == 0 {
		return nil
	}
	lk, err := lock.AcquireFile(s.Dir, lockFile, lockWait, 100*time.Millisecond)
	if err != nil {
		return err
	}
	defer lk.Release()
	done := make(map[int64]bool, len(js))
	for _, j := range js {
		done[j.ID] = true
	}
	var keep []Job
	for _, j := range s.pending() {
		if !done[j.ID] {
			keep = append(keep, j)
		}
	}
	return s.savePending(keep)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	return s
}
