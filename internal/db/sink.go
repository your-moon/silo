package db

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

// EventsFile holds the lease events of the last 7 days, one JSON object per line, in the state dir.
const EventsFile = "db-events.jsonl"

// EventWindow is how long events count for the page.
const EventWindow = 7 * 24 * time.Hour

// FileSink keeps the events and the status in the state dir, where the scan reads them.
type FileSink struct {
	Dir string
	Now func() time.Time

	mu sync.Mutex
	n  int
}

func (s *FileSink) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Event appends one event.
func (s *FileSink) Event(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if os.MkdirAll(s.Dir, 0o755) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, EventsFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	f.Write(append(b, '\n'))
	s.n++
}

// Events returns the events not older than the window.
func (s *FileSink) Events() []Event {
	f, err := os.Open(filepath.Join(s.Dir, EventsFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	cut := s.now().Add(-EventWindow)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Time.After(cut) {
			out = append(out, e)
		}
	}
	return out
}

// Status completes the status with the hit rate from the events, writes it, and rewrites the events file
// without what fell out of the window once it has grown.
func (s *FileSink) Status(st *scan.DBStatus) {
	s.mu.Lock()
	grown := s.n >= 500
	s.n = 0
	s.mu.Unlock()
	ev := s.Events()
	st.Hits, st.Builds, st.Projects = Summarize(ev)
	scan.WriteDBStatus(s.Dir, st)
	if grown {
		s.rewrite(ev)
	}
}

func (s *FileSink) rewrite(ev []Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(s.Dir, ".db-events-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	for _, e := range ev {
		b, _ := json.Marshal(e)
		w.Write(append(b, '\n'))
	}
	if w.Flush() != nil || tmp.Close() != nil {
		return
	}
	os.Chmod(tmp.Name(), 0o644)
	os.Rename(tmp.Name(), filepath.Join(s.Dir, EventsFile))
}
