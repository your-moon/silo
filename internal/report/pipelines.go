package report

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/ci"
)

// The orders of the pipelines page.
const (
	SortNewest  = ""
	SortSlowest = "slowest" // by the time it ran or waited
	SortWaited  = "waited"  // by the time it only waited
)

// MaxPipelines is how many pipelines one answer holds.
const MaxPipelines = 100

// PipelineQuery is what a developer looks for: part of a project path, or a pipeline or job id.
type PipelineQuery struct {
	Text string
	Sort string
	Open int64 // a pipeline to include whatever the rest says: a shared link must show what it points at
	Hour int64 // unix time of an hour: only pipelines that waited or ran in it
}

type pipelineJobView struct {
	ID            int64
	Link          string
	Runner, Host  string
	Failed        bool
	Running       bool
	FailureReason string
	Q, S, E       float64 // queued, started, ended: seconds from the pipeline's start
	WaitS, RunS   float64
	WaitKnown     bool
	QueueSize     int64
}

type pipelineView struct {
	ID                          int64
	Link, Project               string
	Failed, WaitKnown, Running  bool
	Start, End                  time.Time
	ActiveS, RunS, WaitS, IdleS float64
	Segs                        []ci.Seg
	Why                         string
	WaitedFor                   string
	Jobs                        []pipelineJobView
}

type projectCount struct {
	Name      string
	Pipelines int
}

// PipelinesPage answers why pipelines took as long as they did.
type PipelinesPage struct {
	Pipelines []pipelineView
	Matching  int // how many the query matches; Pipelines holds the first MaxPipelines
	Total     int
	Projects  []projectCount
	From      time.Time         // the first of Hours
	Hours     []ci.ActivityHour // all jobs of the week, whatever the query
	AnyWait   bool              // some runner reported a wait: without one, no zero on the page means "did not wait"
	Fresh     Freshness
}

// Freshness says how far behind the runners the page is: a job shows once its host has been scanned after it ended.
type Freshness struct {
	ReadS float64 // since the newest scan of a host that runs jobs
	Late  []LateHost
}

// LateHost is a host whose jobs are missing for longer than a few scans.
type LateHost struct {
	Host string
	S    float64
}

// lateAfter is three missed scans.
const lateAfter = 45 * time.Minute

func freshness(hd []ci.HostData, now time.Time) Freshness {
	f := Freshness{ReadS: -1}
	for _, h := range hd {
		if h.Snap == nil || len(h.Jobs) == 0 {
			continue
		}
		seen := h.Snap.SeenAt()
		if h.Pulse.After(seen) {
			seen = h.Pulse
		}
		age := now.Sub(seen)
		if f.ReadS < 0 || age.Seconds() < f.ReadS {
			f.ReadS = max(0, age.Seconds())
		}
		if age > lateAfter {
			f.Late = append(f.Late, LateHost{h.Name, age.Seconds()})
		}
	}
	return f
}

// gitlabPath links to something inside a project. A project whose path no job named cannot be linked this way.
func gitlabPath(base, project, kind string, id int64) string {
	if base == "" || id <= 0 || !strings.Contains(project, "/") {
		return ""
	}
	return strings.TrimRight(base, "/") + "/" + project + "/-/" + kind + "/" + strconv.FormatInt(id, 10)
}

// PipelinesView picks and orders the pipelines a query asks for. all is newest first.
func PipelinesView(all []ci.Pipeline, hd []ci.HostData, now time.Time, gitlab string, q PipelineQuery) PipelinesPage {
	pg := PipelinesPage{From: ci.Hour0(now), Total: len(all), Fresh: freshness(hd, now), Pipelines: []pipelineView{}}
	counts := map[string]int{}
	text := strings.ToLower(strings.TrimSpace(q.Text))
	id, _ := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64)
	var hit []ci.Pipeline
	var open *ci.Pipeline
	for i, p := range all {
		counts[p.Project]++
		pg.AnyWait = pg.AnyWait || p.WaitKnown
		if q.Open > 0 && p.ID == q.Open {
			open = &all[i]
		}
		if matches(p, text, id) && inHour(p, q.Hour) {
			hit = append(hit, p)
		}
	}
	for n, c := range counts {
		pg.Projects = append(pg.Projects, projectCount{n, c})
	}
	sort.Slice(pg.Projects, func(i, j int) bool {
		if pg.Projects[i].Pipelines != pg.Projects[j].Pipelines {
			return pg.Projects[i].Pipelines > pg.Projects[j].Pipelines
		}
		return pg.Projects[i].Name < pg.Projects[j].Name
	})
	switch q.Sort {
	case SortSlowest:
		sort.SliceStable(hit, func(i, j int) bool { return hit[i].ActiveS() > hit[j].ActiveS() })
	case SortWaited:
		sort.SliceStable(hit, func(i, j int) bool { return hit[i].WaitS > hit[j].WaitS })
	}
	pg.Matching = len(hit)
	if len(hit) > MaxPipelines {
		hit = hit[:MaxPipelines]
	}
	seen := false
	for _, p := range hit {
		seen = seen || p.ID == q.Open
		pg.Pipelines = append(pg.Pipelines, pipelineOf(p, gitlab))
	}
	if open != nil && !seen {
		pg.Pipelines = append([]pipelineView{pipelineOf(*open, gitlab)}, pg.Pipelines...)
	}
	return pg
}

// inHour tells whether one of p's jobs was queued or running in the hour that starts at unix time h.
func inHour(p ci.Pipeline, h int64) bool {
	if h <= 0 {
		return true
	}
	from := time.Unix(h, 0)
	to := from.Add(time.Hour)
	for _, j := range p.Jobs {
		if j.Queued.Before(to) && j.End.After(from) {
			return true
		}
	}
	return false
}

func matches(p ci.Pipeline, text string, id int64) bool {
	if text == "" || strings.Contains(strings.ToLower(p.Project), text) {
		return true
	}
	if id <= 0 {
		return false
	}
	if p.ID == id {
		return true
	}
	for _, j := range p.Jobs {
		if j.ID == id {
			return true
		}
	}
	return false
}

func pipelineOf(p ci.Pipeline, gitlab string) pipelineView {
	v := pipelineView{ID: p.ID, Link: gitlabPath(gitlab, p.Project, "pipelines", p.ID), Project: p.Project, Failed: p.Failed, Running: p.Running, WaitKnown: p.WaitKnown,
		Start: p.Start, End: p.End, ActiveS: p.ActiveS(), RunS: p.RunS, WaitS: p.WaitS, IdleS: p.IdleS, Segs: p.Segs, Why: p.Why, WaitedFor: p.WaitedFor}
	for _, j := range p.Jobs {
		at := func(t time.Time) float64 { return t.Sub(p.Start).Seconds() }
		v.Jobs = append(v.Jobs, pipelineJobView{ID: j.ID, Link: gitlabPath(gitlab, p.Project, "jobs", j.ID), Runner: j.Runner, Host: j.Host,
			Failed: j.Status != "success" && j.Status != ci.StatusRunning, Running: j.Status == ci.StatusRunning, FailureReason: strings.ReplaceAll(j.FailureReason, "_", " "), Q: at(j.Queued), S: at(j.Start), E: at(j.End),
			WaitS: j.WaitS, RunS: j.RunS, WaitKnown: j.WaitKnown, QueueSize: j.QueueSize})
	}
	return v
}

// QueuePage answers where jobs wait: for which runner, at what hour, and whose.
type QueuePage struct {
	Runners  []ci.RunnerQueue
	Projects []ci.ProjectQueue
	From     time.Time // the first of the hourly columns
	AnyWait  bool
	Jobs     int
	Fresh    Freshness
}

// QueueView builds the queue page.
func QueueView(hd []ci.HostData, now time.Time) QueuePage {
	pg := QueuePage{From: ci.Hour0(now), Fresh: freshness(hd, now)}
	pg.Runners, pg.Projects = ci.Queue(hd, now, ci.Window)
	for _, r := range pg.Runners {
		pg.Jobs += r.Jobs
		pg.AnyWait = pg.AnyWait || r.Known > 0
	}
	return pg
}
