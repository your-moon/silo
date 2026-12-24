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

// MaxChanges is how many changes one answer holds.
const MaxChanges = 60

// PipelineQuery is what a developer looks for: part of a project path, title, branch or job name, a merge request as
// "!12", or a pipeline or job id.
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
	Name, Stage   string // as GitLab calls it, empty until it was asked
	Failed        bool
	Allowed       bool // its failure does not fail the pipeline
	Canceled      bool
	Running       bool
	FailureReason string
	Q, S, E       float64 // queued, started, ended: seconds from the pipeline's start
	WaitS, RunS   float64
	WaitKnown     bool
	QueueSize     int64
}

// nextView is the job a pipeline in line waits to start, and the tags a runner needs for it.
type nextView struct {
	Name string
	Tags []string
}

type pipelineView struct {
	ID                          int64
	Link, Project               string
	Status                      string
	WaitKnown, Running          bool
	Source, Branch, SHA, By     string // from GitLab
	Next                        *nextView
	Start, End                  time.Time
	ActiveS, RunS, WaitS, IdleS float64
	Segs                        []ci.Seg
	Why                         string
	WaitedFor                   string
	Jobs                        []pipelineJobView
}

type mrView struct {
	IID          int64
	Link, Branch string
}

// changeView is one line of the page: a merge request with all its pipelines, or a commit without one.
type changeView struct {
	Key, Project, Title  string
	MR                   *mrView
	Status               string
	WaitKnown, Running   bool
	Start, End           time.Time
	ActiveS, RunS, WaitS float64 // of all its pipelines on one clock
	Segs                 []ci.Seg
	Why, WaitedFor       string
	Twice                []ci.Twice
	Pipelines            []pipelineView // oldest first
}

// Asked is how the questions to GitLab go.
type Asked struct {
	On    bool   // a token is configured
	Error string // the last question failed
	Left  int    // pipelines not asked about yet
}

type projectCount struct {
	Name      string
	Pipelines int
}

// PipelinesPage answers why pipelines took as long as they did.
type PipelinesPage struct {
	Changes   []changeView
	Matching  int // how many the query matches; Changes holds the first MaxChanges
	Total     int
	Pipelines int // in all of them
	GitLab    Asked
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

// PipelinesView picks and orders the changes a query asks for. all is newest first.
func PipelinesView(all []ci.Change, hd []ci.HostData, now time.Time, gitlab string, q PipelineQuery) PipelinesPage {
	pg := PipelinesPage{From: ci.Hour0(now), Total: len(all), Fresh: freshness(hd, now), Changes: []changeView{}}
	counts := map[string]int{}
	text := strings.ToLower(strings.TrimSpace(q.Text))
	var hit []ci.Change
	var open *ci.Change
	for i, c := range all {
		counts[c.Project] += len(c.Pipelines)
		pg.Pipelines += len(c.Pipelines)
		for _, p := range c.Pipelines {
			pg.AnyWait = pg.AnyWait || p.WaitKnown
			if q.Open > 0 && p.ID == q.Open {
				open = &all[i]
			}
		}
		if matches(c, text) && (q.Hour <= 0 || c.All.Within(time.Unix(q.Hour, 0), time.Unix(q.Hour, 0).Add(time.Hour))) {
			hit = append(hit, c)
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
		sort.SliceStable(hit, func(i, j int) bool { return hit[i].All.ActiveS() > hit[j].All.ActiveS() })
	case SortWaited:
		sort.SliceStable(hit, func(i, j int) bool { return hit[i].WaitS > hit[j].WaitS })
	}
	pg.Matching = len(hit)
	if len(hit) > MaxChanges {
		hit = hit[:MaxChanges]
	}
	seen := false
	for _, c := range hit {
		seen = seen || open != nil && c.Key == open.Key
		pg.Changes = append(pg.Changes, changeOf(c, gitlab))
	}
	if open != nil && !seen {
		pg.Changes = append([]changeView{changeOf(*open, gitlab)}, pg.Changes...)
	}
	return pg
}

func matches(c ci.Change, text string) bool {
	has := func(s string) bool { return strings.Contains(strings.ToLower(s), text) }
	if text == "" || has(c.Project) || has(c.Title) {
		return true
	}
	if n, ok := strings.CutPrefix(text, "!"); ok {
		return c.MR != nil && strconv.FormatInt(c.MR.IID, 10) == n
	}
	if c.MR != nil && has(c.MR.Branch) {
		return true
	}
	id, _ := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64)
	for _, p := range c.Pipelines {
		if id > 0 && p.ID == id || has(p.Branch()) || len(text) >= 7 && strings.HasPrefix(p.SHA, text) {
			return true
		}
		for _, j := range p.Jobs {
			if id > 0 && j.ID == id || strings.ToLower(j.Name) == text {
				return true
			}
		}
	}
	return false
}

func changeOf(c ci.Change, gitlab string) changeView {
	a := c.All
	v := changeView{Key: c.Key, Project: c.Project, Title: c.Title, Status: c.Status, WaitKnown: a.WaitKnown, Running: a.Running, Start: a.Start, End: a.End,
		ActiveS: a.ActiveS(), RunS: a.RunS, WaitS: c.WaitS, Segs: a.Segs, Why: a.Why, WaitedFor: a.WaitedFor, Twice: c.Twice}
	if c.MR != nil {
		v.MR = &mrView{c.MR.IID, gitlabPath(gitlab, c.Project, "merge_requests", c.MR.IID), c.MR.Branch}
	}
	for _, p := range c.Pipelines {
		v.Pipelines = append(v.Pipelines, pipelineOf(p, gitlab))
	}
	return v
}

func pipelineOf(p ci.Pipeline, gitlab string) pipelineView {
	v := pipelineView{ID: p.ID, Link: gitlabPath(gitlab, p.Project, "pipelines", p.ID), Project: p.Project, Status: p.Status, Running: p.Running, WaitKnown: p.WaitKnown,
		Source: p.Source, Branch: p.Branch(), SHA: p.SHA, By: p.By,
		Start: p.Start, End: p.End, ActiveS: p.ActiveS(), RunS: p.RunS, WaitS: p.WaitS, IdleS: p.IdleS, Segs: p.Segs, Why: p.Why, WaitedFor: p.WaitedFor}
	if p.Next != nil {
		v.Next = &nextView{p.Next.Name, p.Next.Tags}
	}
	for _, j := range p.Jobs {
		at := func(t time.Time) float64 { return t.Sub(p.Start).Seconds() }
		v.Jobs = append(v.Jobs, pipelineJobView{ID: j.ID, Link: gitlabPath(gitlab, p.Project, "jobs", j.ID), Runner: j.Runner, Host: j.Host, Name: j.Name, Stage: j.Stage,
			Failed: j.Failed(), Allowed: j.Allowed, Canceled: j.Canceled(), Running: j.Status == ci.StatusRunning, FailureReason: strings.ReplaceAll(j.FailureReason, "_", " "), Q: at(j.Queued), S: at(j.Start), E: at(j.End),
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
