package pool

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"time"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/report"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

const (
	maxPulseBody    = 4 << 20
	maxPulseSamples = 24 * 60
	maxRunning      = 1000
	maxPulseProcs   = 50
)

// postPulse stores what a host reports every minute: its live file, its samples and the jobs that ended since its
// last scan. The same token rules hold as for a snapshot.
func (s *Server) postPulse(w http.ResponseWriter, r *http.Request) {
	who, status, msg := s.whoIs(r.Header.Get("Authorization"))
	if status != 0 {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, msg, status)
		return
	}
	var m pulse.Message
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPulseBody)).Decode(&m); err != nil {
		http.Error(w, "bad pulse: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !ValidHost(m.Host) || s.isReservedDir(m.Host) || len(m.Samples) > maxPulseSamples || len(m.Live.Running) > maxRunning ||
		len(m.Live.Procs) > maxPulseProcs || len(m.Jobs) > MaxJobsPerSnapshot {
		http.Error(w, "invalid pulse", http.StatusUnprocessableEntity)
		return
	}
	if status, msg := s.mayPushAs(who, m.Host); status != 0 {
		http.Error(w, msg, status)
		return
	}
	dir := filepath.Join(s.Data, m.Host)
	if (state.Store{Dir: dir}).Newest().IsZero() {
		http.Error(w, "no scan of this host yet", http.StatusConflict) // its directory begins with a snapshot
		return
	}
	now := s.Now()
	unlock := s.lockHost(m.Host)
	_, err := jobs.Store{Dir: dir}.Add(cleanJobs(m.Jobs, now), now)
	if err == nil {
		err = load.Store{Dir: dir}.Append(m.Samples, now)
	}
	if err == nil {
		err = pulse.Save(dir, m.Live)
	}
	unlock()
	if err != nil {
		http.Error(w, "store failed", http.StatusInternalServerError)
		return
	}
	s.gen.Add(1)
	w.WriteHeader(http.StatusNoContent)
}

// pulseFresh is how old a pulse may be and still say what runs now: a few missed minutes.
const pulseFresh = 5 * time.Minute

// ciData is what one host contributes to the CI pages. The warm databases are the pulse's when it says something
// newer than the scan did; the stored snapshot is shared with other pages, so the change goes into a copy.
func (s *Server) ciData(host string, snap *scan.Snapshot) ci.HostData {
	h := ci.HostData{Name: host, Snap: snap, Jobs: s.jobsOf(host)}
	if l, at, ok := pulse.Read(filepath.Join(s.Data, host)); ok {
		h.Pulse = at
		if s.Now().Sub(at) < pulseFresh {
			h.Running = l.Running
		}
		if snap != nil && l.DB != nil && (snap.DB == nil || l.DB.Time.After(snap.DB.Time)) {
			cp := *snap
			cp.DB = l.DB
			h.Snap = &cp
		}
	}
	return h
}

// lives are the live files of the hosts in view, by name.
func (s *Server) lives(v *fleetView) map[string]report.Live {
	out := map[string]report.Live{}
	for _, h := range v.ci {
		if l, at, ok := pulse.Read(filepath.Join(s.Data, h.Name)); ok {
			out[h.Name] = report.Live{Live: l, At: at, Fresh: s.Now().Sub(at) < pulseFresh, Since: load.Store{Dir: filepath.Join(s.Data, h.Name)}.First()}
		}
	}
	return out
}

// samples reads one host's load between two times.
func (s *Server) samples(host string, from, to time.Time) []load.Sample {
	xs, _ := load.Store{Dir: filepath.Join(s.Data, host)}.Range(from, to)
	return xs
}
