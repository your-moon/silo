package pool

import (
	"net/http"
	"path/filepath"
	"time"

	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/pulse"
)

// pressureFresh is how old a reading may be and still say how busy a host is now: two missed minutes.
const pressureFresh = 3 * time.Minute

// PressureResponse is the answer of GET /api/v1/pressure: how busy each host was in the last minute it told of.
type PressureResponse struct {
	Hosts map[string]HostPressure `json:"hosts"`
}

// HostPressure is one host's newest load sample. The *_psi are the share of the sample's time, in percent, in which
// at least one task waited for that resource (the kernel's "some").
type HostPressure struct {
	CPUPSI     float64 `json:"cpu_psi"`
	IOPSI      float64 `json:"io_psi"`
	MemPSI     float64 `json:"mem_psi"`
	CPUPct     float64 `json:"cpu_pct"`
	AgeSeconds int64   `json:"age_seconds"` // since the end of the sample
	Fresh      bool    `json:"fresh"`
}

// apiPressure lets a CI job see how busy other hosts are, such as the one its virtual runner is on. It reads one
// small file per host and no snapshot. A host that has never told its load is left out: zeros would say it is idle.
func (s *Server) apiPressure(w http.ResponseWriter, r *http.Request) {
	out := PressureResponse{Hosts: map[string]HostPressure{}}
	now := s.Now()
	for _, name := range s.hostNames() {
		if p, ok := hostPressure(filepath.Join(s.Data, name), now); ok {
			out.Hosts[name] = p
		}
	}
	writeUI(w, out)
}

func hostPressure(dir string, now time.Time) (HostPressure, bool) {
	live, at, ok := pulse.Read(dir)
	if !ok {
		return HostPressure{}, false
	}
	last := live.Last
	if last == nil { // right after a boot there is nothing to compare the counters with; this reads a day of samples
		if last = (load.Store{Dir: dir}).Last(now); last == nil {
			return HostPressure{}, false
		}
	}
	// at is by this server's clock, the two times in the pulse by the host's: a clock that is wrong does not count.
	age := max(0, now.Sub(at)) + max(0, live.Time.Sub(time.Unix(last.T, 0)))
	return HostPressure{CPUPSI: last.PCPU, IOPSI: last.PIO, MemPSI: last.PMem, CPUPct: last.CPU,
		AgeSeconds: int64(age / time.Second), Fresh: age <= pressureFresh}, true
}
