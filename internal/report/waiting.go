package report

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/ci"
	gl "github.com/your-moon/silo/internal/gitlab"
)

// waitingFresh is how long GitLab may answer nothing before its list no longer counts as what waits now.
const waitingFresh = 2 * time.Minute

// waitingGroup is the jobs of one pipeline that wait for the same reason.
type waitingGroup struct {
	Key        string
	Project    string
	PipelineID int64
	Title      string // of the merge request, else the branch
	MR         int64
	By         string
	Link       string // to the pipeline in GitLab
	Known      bool   // Silo lists this pipeline, so it can be opened here
	Stuck      bool   // no runner takes its tags
	Tags       []string
	Jobs       []string
	SinceS     float64
	Hosts      []string // servers that have run a job with these tags
	Free       bool     // one of them has a free slot
	Ahead      int      // jobs queued before these for one of the same servers
}

// WaitingPage is which jobs wait and for what.
type WaitingPage struct {
	Known          bool    // GitLab said so a moment ago: else only the runners' count is left
	On             bool    // the server has a GitLab token
	Error          string  // why GitLab did not answer the last time
	AskedS         float64 // seconds since it last did, -1 never
	Waiting, Stuck int     // jobs
	Partial        bool    // not every job was read
	Capped         bool    // not every active project was asked
	Limited        bool    // ui_projects hides other teams' jobs
	Others         int     // of theirs, how many wait for a runner
	Groups         []waitingGroup
}

// takes is what one runner has been seen to run.
type takes struct {
	host     string
	name     string
	tags     map[string]bool
	untagged bool
	projects map[string]bool
}

func (t *takes) job(tags []string) bool {
	if len(tags) == 0 {
		return t.untagged
	}
	return !slices.ContainsFunc(tags, func(tag string) bool { return !t.tags[tag] })
}

// taken reads from the jobs on record which tags each runner takes: it must have every tag of a job it ran.
func taken(hd []ci.HostData, told Told) []*takes {
	var out []*takes
	for _, h := range hd {
		by := map[string]*takes{}
		saw := func(runner, token, project string, projectID, pipeline, job int64) {
			j, ok := told(projectID, pipeline).Jobs[job]
			if !ok {
				return
			}
			t := by[runner+"/"+token]
			if t == nil {
				t = &takes{host: h.Name, name: runner, tags: map[string]bool{}, projects: map[string]bool{}}
				by[runner+"/"+token] = t
				out = append(out, t)
			}
			t.projects[project] = true
			t.untagged = t.untagged || len(j.Tags) == 0
			for _, tag := range j.Tags {
				t.tags[tag] = true
			}
		}
		for _, j := range h.Jobs {
			saw(j.RunnerName, j.Runner, j.Project, j.ProjectID, j.PipelineID, j.ID)
		}
		for _, j := range h.Running {
			saw(j.RunnerName, j.Runner, j.Project, j.ProjectID, j.PipelineID, j.ID)
		}
	}
	return out
}

// servers are the hosts that can take a job: those that ran such a job of its project, else any that ran such a job.
func servers(all []*takes, project string, tags []string) []string {
	var own, any []string
	for _, t := range all {
		if !t.job(tags) {
			continue
		}
		any = append(any, t.host)
		if t.projects[project] {
			own = append(own, t.host)
		}
	}
	if len(own) == 0 {
		own = any
	}
	slices.Sort(own)
	return slices.Compact(own)
}

// Waiting builds the list from GitLab's last answer. on says the server has a token, known whether a pipeline is one
// Silo lists.
func Waiting(q gl.Queue, asked string, on bool, hd []ci.HostData, lives map[string]Live, now time.Time, gitlab string, told Told, known func(pipeline int64) bool, own *Own) WaitingPage {
	pg := WaitingPage{On: on, Error: asked, AskedS: -1, Limited: own != nil, Groups: []waitingGroup{}}
	if !q.At.IsZero() {
		pg.AskedS = max(0, now.Sub(q.At).Seconds())
	}
	if q.Heard.IsZero() || now.Sub(q.Heard) > waitingFresh {
		return pg
	}
	pg.Known, pg.Partial, pg.Capped = true, q.Partial, q.Capped

	// A runner is free when its host has a free slot and it is below its own limit.
	full := map[[2]string]bool{}
	free := map[string]bool{}
	for _, h := range hd {
		busy, by := 0, map[string]int{}
		for _, t := range h.Running {
			if !ended(h.Jobs, t) {
				busy++
				by[t.RunnerName]++
			}
		}
		free[h.Name] = lives[h.Name].Fresh && busy < h.SlotsOf()
		for name, n := range by {
			limit := 0
			if h.Snap != nil {
				limit = h.Snap.Runner.LimitOf(name)
			}
			full[[2]string{h.Name, name}] = limit > 0 && n >= limit
		}
	}
	runners := taken(hd, told)

	jobs := slices.Clone(q.Jobs)
	sort.SliceStable(jobs, func(i, j int) bool {
		if !jobs[i].Since.Equal(jobs[j].Since) {
			return jobs[i].Since.Before(jobs[j].Since)
		}
		return jobs[i].JobID < jobs[j].JobID
	})
	at := map[string]int{}
	var before [][]string // the servers of every job that waits for one, oldest first
	for _, j := range jobs {
		tags := slices.Clone(j.Tags)
		slices.Sort(tags)
		var hosts []string
		// Another team's job is only a place in the line: counted ahead of others, never listed.
		if !own.Shows(j.Project) {
			if !j.Stuck {
				pg.Others++
				before = append(before, servers(runners, j.Project, tags))
			}
			continue
		}
		if j.Stuck {
			pg.Stuck++
		} else {
			pg.Waiting++
			hosts = servers(runners, j.Project, tags)
		}
		key := strconv.FormatInt(j.PipelineID, 10) + " " + strconv.FormatBool(j.Stuck) + " " + strings.Join(tags, ",")
		n, ok := at[key]
		if !ok {
			g := waitingGroup{Key: key, Project: j.Project, PipelineID: j.PipelineID, Title: j.Ref, By: j.By, Link: gitlabPath(gitlab, j.Project, "pipelines", j.PipelineID),
				Known: known(j.PipelineID), Stuck: j.Stuck, Tags: tags, SinceS: max(0, now.Sub(j.Since).Seconds()), Hosts: hosts,
				Free: slices.ContainsFunc(runners, func(t *takes) bool {
					return t.job(tags) && slices.Contains(hosts, t.host) && free[t.host] && !full[[2]string{t.host, t.name}]
				})}
			if j.MR != nil {
				g.Title, g.MR = j.MR.Title, j.MR.IID
			}
			for _, other := range before {
				if slices.ContainsFunc(other, func(h string) bool { return slices.Contains(hosts, h) }) {
					g.Ahead++
				}
			}
			n = len(pg.Groups)
			at[key] = n
			pg.Groups = append(pg.Groups, g)
		}
		pg.Groups[n].Jobs = append(pg.Groups[n].Jobs, j.Name)
		if !j.Stuck {
			before = append(before, hosts)
		}
	}
	// What never starts comes first; within each the oldest.
	sort.SliceStable(pg.Groups, func(i, j int) bool { return pg.Groups[i].Stuck && !pg.Groups[j].Stuck })
	return pg
}
