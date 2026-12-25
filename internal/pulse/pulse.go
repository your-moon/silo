// Package pulse is what a host tells every minute: the CI jobs it runs now, and how busy its CPU, memory and disks
// were since the last minute. The scan says what fills the disks and takes minutes; this takes milliseconds, so the
// pages are a minute behind and not a quarter of an hour.
package pulse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/scan"
)

const (
	LiveFile = "live.json"
	prevFile = "load.prev.json" // the last reading of the kernel's counters

	// resend is how many samples each message repeats, so that a server that was away for a while misses none.
	resend = 30 * time.Minute

	// The modification time of emergencyStamp says when the emergency command last started. The file stays empty, so
	// that it can still be written when the disk that is full is this one.
	emergencyStamp    = "emergency-apply.stamp"
	emergencyCooldown = 3 * time.Minute
)

// Live is a host now.
type Live struct {
	Time     time.Time    `json:"time"`
	Facts    load.Facts   `json:"facts"`
	Last     *load.Sample `json:"last,omitempty"`
	Procs    []load.Proc  `json:"procs,omitempty"` // what used the CPU since the reading before, and what holds memory
	Running  []jobs.Taken `json:"running,omitempty"`
	JobsNote string       `json:"jobs_note,omitempty"` // why Running is not known
	LoadNote string       `json:"load_note,omitempty"` // why Last is not known

	LowDisk []string `json:"low_disk,omitempty"` // mount points with less free than --emergency-free-pct

	DB *scan.DBStatus `json:"db,omitempty"` // what silo db serve last wrote, nil where it does not run
}

// Message is what a host sends to its pool server.
type Message struct {
	Host    string        `json:"host"`
	Live    Live          `json:"live"`
	Samples []load.Sample `json:"samples,omitempty"`
	Jobs    []jobs.Job    `json:"jobs,omitempty"` // finished, and in no snapshot yet
}

// reading is what one pulse leaves for the next to compare with.
type reading struct {
	Counters load.Counters `json:"counters"`
	Procs    load.Procs    `json:"procs"`
}

// Take reads the journal and the kernel's counters once and records both in dir, the host's state directory, with
// the status the database daemon last left there and the mounts Emergency.Check found low.
func Take(ctx context.Context, dir, root string, src jobs.Source, low []string, now time.Time) (Message, error) {
	m := Message{Live: Live{Time: now.UTC(), LowDisk: low, DB: scan.ReadDBStatus(dir)}}
	c, facts, lerr := load.Read(root, now) // first: a long read of the journal must not count into the interval
	res, err := jobs.Store{Dir: dir}.Collect(ctx, src, now)
	if err != nil {
		m.Live.JobsNote = err.Error()
	} else {
		m.Jobs, m.Live.Running, m.Live.JobsNote = res.Pending, res.Running, res.Note
	}
	st := load.Store{Dir: dir}
	if lerr != nil {
		m.Live.LoadNote = lerr.Error()
	} else {
		m.Live.Facts = facts
		var prev reading
		if b, err := os.ReadFile(filepath.Join(dir, prevFile)); err == nil && json.Unmarshal(b, &prev) == nil {
			if s, ok := load.Between(prev.Counters, c, len(m.Live.Running)); ok {
				m.Live.Last = &s
				if err := st.Append([]load.Sample{s}, now); err != nil {
					return m, fmt.Errorf("saving the load: %w", err)
				}
			}
		}
		var procs load.Procs
		m.Live.Procs, procs = load.Top(root, prev.Procs, prev.Counters, c)
		if err := save(dir, prevFile, reading{c, procs}); err != nil {
			return m, err
		}
	}
	m.Samples, _ = st.Range(now.Add(-resend), now)
	return m, Save(dir, m.Live)
}

// Emergency looks for disks that fill up faster than the cleanup timer comes round, and starts a command for them.
// Whatever goes wrong with it is logged and nothing else: the pulse goes on.
type Emergency struct {
	FreePct float64                     // a mount with less free than this is low; 0 is off
	Cmd     string                      // for sh -c, at most once per emergencyCooldown; empty only reports
	Disks   func() ([]scan.Disk, error) // the disks as they are now; those it could read also with an error
	Log     *slog.Logger
}

// Check returns the mounts that are low now and starts the command if there are any. It comes before Take, which
// fails when the full disk is the one it writes to. The command runs beside the pulse; wait returns when it ended,
// which is at the end of ctx at the latest.
func (e Emergency) Check(ctx context.Context, dir string, now time.Time) (low []string, wait func()) {
	wait = func() {}
	if e.FreePct <= 0 {
		return nil, wait
	}
	disks, err := e.Disks()
	if err != nil {
		e.Log.Warn("emergency_disks_unread", "error", err.Error())
	}
	for _, d := range disks {
		if d.Used+d.Free > 0 && 100-d.UsedPct() < e.FreePct {
			low = append(low, d.Mount)
		}
	}
	if len(low) == 0 {
		return nil, wait
	}
	action := "none"
	if e.Cmd != "" {
		switch due, err := emergencyDue(dir, now); {
		case err != nil: // without the stamp it would start every minute
			action = "not_started"
			e.Log.Error("emergency_stamp_failed", "error", err.Error())
		case !due:
			action = "cooldown"
		default:
			action = "started"
			wait = e.start(ctx)
		}
	}
	e.Log.Warn("emergency_low_disk", "mounts", low, "threshold_free_pct", e.FreePct, "action", action)
	return low, wait
}

// emergencyDue says whether the last start is long enough ago, and if so records this one. A stamp from the future
// (the clock was set back) does not count.
func emergencyDue(dir string, now time.Time) (bool, error) {
	p := filepath.Join(dir, emergencyStamp)
	fi, err := os.Stat(p)
	if err == nil {
		if age := now.Sub(fi.ModTime()); age >= 0 && age < emergencyCooldown {
			return false, nil
		}
		err = os.Remove(p) // it may be another user's, whose time cannot be set
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		return false, err
	}
	return true, os.Chtimes(p, now, now)
}

func (e Emergency) start(ctx context.Context) (wait func()) {
	var out tail
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", e.Cmd)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so that what the shell started ends with it
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	failed := func(err error) {
		// Not the command itself, which may hold a token.
		e.Log.Error("emergency_command_failed", "error", err.Error(), "output", strings.TrimSpace(string(out)))
	}
	if err := cmd.Start(); err != nil {
		failed(err)
		return func() {}
	}
	done := make(chan struct{})
	go func() { // at once: a command that ended well must not be cut off, and called failed, because the pulse is slow
		defer close(done)
		// ErrWaitDelay: it ended well and left something running that holds its output.
		if err := cmd.Wait(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			failed(err)
		}
	}()
	return func() { <-done }
}

// tail keeps the end of what is written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if over := len(*t) - 1024; over > 0 {
		*t = append(tail(nil), (*t)[over:]...)
	}
	return len(p), nil
}

// Save writes the live file.
func Save(dir string, l Live) error { return save(dir, LiveFile, l) }

// Read returns a host's live file and when it was written, by the clock of the machine that wrote it here (for a
// pushed one the server's). ok is false for a host that sends no pulse.
func Read(dir string) (l Live, at time.Time, ok bool) {
	p := filepath.Join(dir, LiveFile)
	fi, err := os.Stat(p)
	if err != nil {
		return l, at, false
	}
	b, err := os.ReadFile(p)
	if err != nil || json.Unmarshal(b, &l) != nil {
		return l, at, false
	}
	return l, fi.ModTime(), true
}

func save(dir, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pulse-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
