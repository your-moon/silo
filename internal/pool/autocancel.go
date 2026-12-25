package pool

import (
	"context"
	"slices"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
)

const (
	autoCancelEvery    = 30 * time.Second
	autoCancelMaxPause = 10 * time.Minute
)

func (s *Server) newAutoCanceler(r *gitlab.Reader) *gitlab.AutoCanceler {
	return &gitlab.AutoCanceler{Reader: r, Log: logger, Typical: s.typicalJobs}
}

// AutoCancel cancels redundant pipelines until ctx ends, as auto_cancel of the fleet.yaml of that moment says. After an
// error it waits longer each time.
func (s *Server) AutoCancel(ctx context.Context) {
	if s.canceler == nil {
		return
	}
	pause := autoCancelEvery
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		if err := s.autoCancelRound(ctx); err != nil {
			pause = min(2*pause, autoCancelMaxPause)
		} else {
			pause = autoCancelEvery
		}
	}
}

func (s *Server) autoCancelRound(ctx context.Context) error {
	rule := s.autoCancelRule()
	var projects []gitlab.Project
	if rule.Mode != gitlab.ModeOff {
		projects = s.busyProjects()
	}
	return s.canceler.Round(ctx, rule, projects)
}

// autoCancelRule is auto_cancel of the current fleet.yaml. While the file is refused the rule is off: what was refused
// may be the edit that turns it off or protects one more branch.
func (s *Server) autoCancelRule() gitlab.AutoCancelRule {
	fl, ferr := s.Fleet()
	c := fl.AutoCancel()
	if ferr != "" {
		c.Mode = gitlab.ModeOff
	}
	return gitlab.AutoCancelRule{Mode: c.Mode, SameCommitPushMR: *c.SameCommitPushMR, SupersededMR: *c.SupersededMR,
		ProtectBranches: c.ProtectBranches, ProtectJobs: c.ProtectJobs, MinAge: time.Duration(c.MinAgeSeconds) * time.Second}
}

// busyProjects are the projects with a pipeline that is not done, as the runners and GitLab last said, so GitLab is
// asked about no other. A project whose jobs did not reach these runners within the week is not touched, though the
// token may see it: canceling its pipelines frees no slot here.
func (s *Server) busyProjects() []gitlab.Project {
	out := s.openProjects()
	ours := map[int64]bool{}
	for _, p := range s.allPipelines(s.current()) {
		ours[p.ProjectID] = true
	}
	q, _ := s.GitLab.Waiting()
	for _, j := range q.Jobs {
		if j.ProjectID > 0 && ours[j.ProjectID] && !slices.ContainsFunc(out, func(p gitlab.Project) bool { return p.ID == j.ProjectID }) {
			out = append(out, gitlab.Project{ID: j.ProjectID, Path: j.Project})
		}
	}
	return out
}

// typicalJobs is the median time of each job name of a project over the week, of the runs that passed.
func (s *Server) typicalJobs(project int64) map[string]float64 {
	runs := map[string][]float64{}
	for _, p := range s.allPipelines(s.current()) {
		if p.ProjectID != project {
			continue
		}
		for _, j := range p.Jobs {
			if j.Name != "" && j.Status == "success" {
				runs[j.Name] = append(runs[j.Name], j.RunS)
			}
		}
	}
	out := make(map[string]float64, len(runs))
	for name, xs := range runs {
		slices.Sort(xs)
		out[name] = xs[len(xs)/2]
	}
	return out
}

// AutoCancelStats is what AutoCancel did since the server started, off without a GitLab token. It knows no
// ui_projects: a page has to filter Recent by its own.
func (s *Server) AutoCancelStats() gitlab.AutoCancelStats {
	out := s.canceler.Stats()
	if s.canceler == nil {
		return out
	}
	out.Mode = s.autoCancelRule().Mode // of now, not of the last round
	if _, ferr := s.Fleet(); ferr != "" {
		out.LastError = "fleet.yaml is refused: no pipeline is canceled until it is read again"
	}
	return out
}
