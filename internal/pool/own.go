package pool

import (
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/fleet"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/report"
)

// own is what the pages may name under ui_projects of fleet.yaml, nil when it is not set. Every UI answer is built
// from what it lets through.
func (s *Server) own(v *fleetView) *report.Own {
	fl, _ := s.Fleet()
	list := fl.UIProjects()
	if len(list) == 0 {
		return nil
	}
	var paths []string
	q, _ := s.GitLab.Waiting()
	for _, j := range q.Jobs {
		paths = append(paths, j.Project)
	}
	for _, m := range s.Memo.Store.AllStats() {
		paths = append(paths, m.Label)
	}
	for _, h := range v.hosts {
		for _, w := range h.Owners {
			paths = append(paths, w.Owner)
		}
	}
	return report.NewOwn(func(p string) bool { return fleet.Under(list, p) }, v.ci, paths)
}

func ownHosts(o *report.Own, in []*insight.Host) []*insight.Host {
	out := make([]*insight.Host, len(in))
	for i, h := range in {
		out[i] = o.Host(h)
	}
	return out
}

// shown are the pipelines the pages may list. The Reader is still asked about all of them.
func (s *Server) shown(v *fleetView, o *report.Own) []ci.Pipeline {
	all := s.allPipelines(v)
	if o == nil {
		return all
	}
	var out []ci.Pipeline
	for _, p := range all {
		if o.Shows(p.Project) {
			out = append(out, p)
		}
	}
	return out
}
