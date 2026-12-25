package ci

import (
	"fmt"
	"sort"
	"time"

	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
)

// This file looks at jobs by the name GitLab gives them. The runner logs no name, so a job of a pipeline GitLab was
// not asked about has none, and nothing here guesses one.

const (
	// RecentWindow is what "recently" means when a job's time is held against what it used to be.
	RecentWindow = 48 * time.Hour

	minRecentRuns  = 3 // passing runs each side of that comparison needs
	minEarlierRuns = 5
	slowerBy       = 1.5
	slowerByS      = 15 // seconds: half as long again is nothing for a job of 5 s
)

// NamedJob is a finished job with what GitLab says about it.
type NamedJob struct {
	jobs.Job
	Host    string
	Project string // as the other tables name it
	Name    string // empty until GitLab was asked
	SHA     string // the commit it ran for, empty likewise
}

// Named are the jobs that ended in the window. told may be nil: then no job has a name.
func Named(hs []HostData, told func(project, pipeline int64) gitlab.Info, now time.Time, window time.Duration) []NamedJob {
	type key struct{ project, pipeline int64 }
	infos := map[key]gitlab.Info{}
	idPath := projectPaths(hs)
	var out []NamedJob
	for _, h := range hs {
		for _, j := range h.Jobs {
			if now.Sub(j.Time) > window || j.Time.After(now.Add(time.Hour)) {
				continue
			}
			path := j.Project
			if path == "" {
				path = idPath[j.ProjectID]
			}
			n := NamedJob{Job: j, Host: h.Name, Project: projKey(j.ProjectID, path)}
			if told != nil && j.PipelineID > 0 {
				k := key{j.ProjectID, j.PipelineID}
				i, ok := infos[k]
				if !ok {
					i = told(j.ProjectID, j.PipelineID)
					infos[k] = i
				}
				n.Name, n.SHA = i.Jobs[j.ID].Name, i.SHA
			}
			out = append(out, n)
		}
	}
	return out
}

// flakes marks the failures that say nothing about the code: the same job passed on the same commit as well.
func flakes(js []NamedJob) []bool {
	type key struct{ project, sha, name string }
	passed := map[key]bool{}
	for _, j := range js {
		if j.OK() && j.Name != "" && j.SHA != "" {
			passed[key{j.Project, j.SHA, j.Name}] = true
		}
	}
	out := make([]bool, len(js))
	for i, j := range js {
		out[i] = j.Failed() && passed[key{j.Project, j.SHA, j.Name}]
	}
	return out
}

// JobName is one job of a project, by name, over the window.
type JobName struct {
	Name           string
	Jobs           int
	Passed, Failed int
	Flakes         int     // failures on a commit the same job passed on too
	P50S, P90S     float64 // of the runs that passed

	// The last RecentWindow against the days before it, runs that passed only.
	Recent, Earlier         int
	RecentP50S, EarlierP50S float64
	Regression              bool
	Note                    string // the regression in words
}

// JobNames is every project's jobs by name, the slowest first. Jobs without a name are in none.
func JobNames(js []NamedJob, now time.Time) map[string][]JobName {
	type key struct{ project, name string }
	type acc struct {
		row                  JobName
		all, recent, earlier []float64
	}
	by := map[key]*acc{}
	flaky := flakes(js)
	for i, j := range js {
		if j.Name == "" {
			continue
		}
		k := key{j.Project, j.Name}
		a := by[k]
		if a == nil {
			a = &acc{row: JobName{Name: j.Name}}
			by[k] = a
		}
		a.row.Jobs++
		switch {
		case j.OK():
			a.row.Passed++
			a.all = append(a.all, j.DurationS)
			if now.Sub(j.Time) <= RecentWindow {
				a.recent = append(a.recent, j.DurationS)
			} else {
				a.earlier = append(a.earlier, j.DurationS)
			}
		case j.Failed():
			a.row.Failed++
		}
		if flaky[i] {
			a.row.Flakes++
		}
	}
	out := map[string][]JobName{}
	for k, a := range by {
		r := a.row
		r.P50S, r.P90S = percentiles(a.all)
		r.Recent, r.Earlier = len(a.recent), len(a.earlier)
		r.RecentP50S, _ = percentiles(a.recent)
		r.EarlierP50S, _ = percentiles(a.earlier)
		// Against the days before, not the whole week: a job that runs often fills the week's median with its slow
		// runs within hours and would hide its own slowdown.
		if r.Recent >= minRecentRuns && r.Earlier >= minEarlierRuns && r.RecentP50S >= slowerBy*r.EarlierP50S && r.RecentP50S-r.EarlierP50S >= slowerByS {
			r.Regression = true
			r.Note = fmt.Sprintf("typically %s in the last 48 hours, %s before", Secs(r.RecentP50S), Secs(r.EarlierP50S))
		}
		out[k.project] = append(out[k.project], r)
	}
	for _, rows := range out {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].P50S != rows[j].P50S {
				return rows[i].P50S > rows[j].P50S
			}
			return rows[i].Name < rows[j].Name
		})
	}
	return out
}
