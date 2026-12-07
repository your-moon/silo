package pool

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/agentcfg"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/topo"
)

// hostsIn lists every host with a readable snapshot, for the topology.
func (s *Server) hostsIn() []topo.HostIn {
	var out []topo.HostIn
	for _, n := range s.hostNames() {
		l, err := s.loaded(n)
		if err != nil {
			continue
		}
		out = append(out, topo.HostIn{Name: n, Snap: l.Cur, Week: l.Week, Cfg: s.cfgFor(n)})
	}
	return out
}

// growthFor is what the guests backed by host's disks may still grow, by mount.
func (s *Server) growthFor(host string) map[string]topo.GrowthInfo {
	in := s.hostsIn()
	return topo.Growths(host, topo.Join(in), topo.GuestStates(in, s.Now()))
}

// notePSI keeps the pressure a host sent with its config fetch.
func (s *Server) notePSI(host, header string) {
	v, err := strconv.ParseFloat(strings.TrimSpace(header), 64)
	if err != nil || v < 0 || v > 100 {
		return
	}
	s.mu.Lock()
	s.psi[host] = topo.Sample{Full: v, At: s.Now()}
	s.mu.Unlock()
}

// hostPSI is the pressure of a backing host: the later of what it sent with its last config fetch and what its
// newest scan recorded.
func (s *Server) hostPSI(host string, snap *scan.Snapshot) (topo.Sample, bool) {
	s.mu.Lock()
	smp := s.psi[host]
	s.mu.Unlock()
	if snap != nil && snap.IOFull != nil {
		smp = topo.Newest(smp, topo.Sample{Full: *snap.IOFull, At: snap.Time})
	}
	return smp, !smp.At.IsZero()
}

// peersFor is what one host is told along with its config.
func (s *Server) peersFor(host string) topo.Peers {
	in := s.hostsIn()
	links := topo.Join(in)
	p := topo.Peers{Guests: topo.Growths(host, links, topo.GuestStates(in, s.Now()))}
	for _, l := range links {
		if l.Guest != host {
			continue
		}
		for _, h := range in {
			if h.Name != l.Backing {
				continue
			}
			if smp, ok := s.hostPSI(l.Backing, h.Snap); ok {
				age := s.Now().Sub(smp.At)
				if age < 0 {
					age = 0
				}
				p.HostPSI = &topo.HostPSI{Host: l.Backing, Full: smp.Full, AgeSeconds: int64(age / time.Second)}
			}
		}
	}
	return p
}

func (s *Server) setPeersHeader(w http.ResponseWriter, host string) {
	p := s.peersFor(host)
	if len(p.Guests) == 0 && p.HostPSI == nil {
		return
	}
	if b, err := json.Marshal(p); err == nil {
		w.Header().Set(agentcfg.PeersHeader, string(b))
	}
}

// topology is what the pool page prints about shared hardware and shared services.
func (s *Server) topology(in []topo.HostIn) topo.View {
	seen := map[string]bool{}
	var services []config.Service
	add := func(c *config.Config) {
		if c == nil {
			return
		}
		for _, sv := range c.Services {
			if !seen[sv.Name] {
				seen[sv.Name] = true
				services = append(services, sv)
			}
		}
	}
	for _, h := range in {
		add(h.Cfg)
	}
	add(s.Cfg)
	fl, _ := s.Fleet()
	var members func(string) []string
	if fl != nil {
		members = fl.Members
	}
	return topo.Describe(in, services, members)
}

func (s *Server) topoPtr() *topo.View { v := s.topology(s.hostsIn()); return &v }
