// Package pulse is what a host tells every minute: the CI jobs it runs now, and how busy its CPU, memory and disks
// were since the last minute. The scan says what fills the disks and takes minutes; this takes milliseconds, so the
// pages are a minute behind and not a quarter of an hour.
package pulse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// the status the database daemon last left there.
func Take(ctx context.Context, dir, root string, src jobs.Source, now time.Time) (Message, error) {
	m := Message{Live: Live{Time: now.UTC(), DB: scan.ReadDBStatus(dir)}}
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
