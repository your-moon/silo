package report

import (
	"sort"
	"time"

	"github.com/your-moon/silo/internal/ci"
	gl "github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/load"
	"github.com/your-moon/silo/internal/pulse"
)

// Live is a host's live file as the server has it.
type Live struct {
	pulse.Live
	At    time.Time // when it came, by this server's clock
	Fresh bool
	Since time.Time // the first load sample on record
}

// Samples reads a host's load between two times.
type Samples func(host string, from, to time.Time) []load.Sample

// Told is what GitLab said about a pipeline, the zero Info when it was not asked.
type Told func(project, pipeline int64) gl.Info

type holderView struct {
	ID, PipelineID          int64
	Name                    string // the job's, from GitLab
	Link                    string // to the job in GitLab
	Project, Runner, Status string
	HeldS                   float64
	From, To                float64 // seconds from the start of the wait
	Same                    bool    // of the waiting job's own pipeline
}

type waitView struct {
	JobID                int64
	Host                 string
	S                    float64
	Slots, Limit         int
	FullS, LimitS, FreeS float64
	Ahead, Later         int
	Why                  string
	Holders              []holderView
	More                 int     // holders not listed
	MoreS                float64 // and how long they held a slot, together
}

// LoadPoint is one point of a chart. Mem is a share of the machine's memory.
type LoadPoint struct {
	T                                          int64
	CPU, IOWait, Steal, PCPU, PMem, PIO, Load1 float64
	Mem                                        float64
	Jobs                                       int
}

func points(in []load.Sample, mem int64) []LoadPoint {
	out := make([]LoadPoint, len(in))
	for i, x := range in {
		out[i] = LoadPoint{T: x.T, CPU: x.CPU, IOWait: x.IOWait, Steal: x.Steal, PCPU: x.PCPU, PMem: x.PMem, PIO: x.PIO, Load1: x.Load1, Mem: share(x.Mem, mem), Jobs: x.Jobs}
	}
	return out
}

func share(n, of int64) float64 {
	if of <= 0 {
		return 0
	}
	return float64(int(1000*float64(n)/float64(of)+.5)) / 10
}

// ranView is how busy the server was while a job ran.
type ranView struct {
	JobID int64
	Known float64 // seconds of the run the samples cover
	LoadPoint
}

type serverLoad struct {
	Host   string
	Cores  int
	MemB   int64
	Since  *time.Time // the first sample on record, nil without any
	Points []LoadPoint
}

// PipelineDetailPage is what a developer asks after seeing that a pipeline was slow.
type PipelineDetailPage struct {
	ID      int64
	Waits   []waitView // of the jobs that waited, in the order they started
	Ran     []ranView
	Servers []serverLoad // the servers its jobs ran on, from its first queued job to its end
	Ahead   []neighbour  // pipelines that held slots while its jobs waited
	Behind  []neighbour  // pipelines whose jobs waited while its own held slots
}

// neighbour is another pipeline in the same line, as a developer knows it.
type neighbour struct {
	PipelineID         int64 // 0: its runner names no pipeline
	Project, Title, By string
	MR                 int64
	Jobs               int
	S                  float64
}

const (
	maxHolders   = 60
	worthExplain = 10 // seconds: a shorter wait needs no reason
	maxPoints    = 240
)

// PipelineDetail builds it.
func PipelineDetail(p ci.Pipeline, hd []ci.HostData, lives map[string]Live, now time.Time, gitlab string, samples Samples, told Told) PipelineDetailPage {
	pg := PipelineDetailPage{ID: p.ID, Waits: []waitView{}, Ran: []ranView{}, Servers: []serverLoad{}}
	ahead, behind := ci.Around(p, hd, now)
	pg.Ahead, pg.Behind = neighbours(ahead, told), neighbours(behind, told)
	by := map[string]ci.HostData{}
	for _, h := range hd {
		by[h.Name] = h
	}
	seen := map[string]bool{}
	for _, j := range p.Jobs {
		h := by[j.Host]
		l := lives[j.Host]
		mem := l.Facts.Mem
		if j.WaitS >= worthExplain {
			if w, ok := h.ExplainWait(j.ID, now); ok {
				pg.Waits = append(pg.Waits, waitOf(j, w, gitlab, told))
			}
		}
		if !seen[j.Host] {
			seen[j.Host] = true
			s := serverLoad{Host: j.Host, Cores: l.Facts.Cores, MemB: mem}
			if !l.Since.IsZero() {
				s.Since = &l.Since
			}
			step := max(time.Minute, p.End.Sub(p.Start)/maxPoints).Truncate(time.Minute)
			s.Points = points(load.Thin(samples(j.Host, p.Start.Add(-time.Minute), p.End.Add(time.Minute)), step), mem)
			pg.Servers = append(pg.Servers, s)
		}
		// A sample belongs to the run when its interval ends inside it: one that began before says mostly other things.
		if in := samples(j.Host, j.Start.Add(30*time.Second), j.End.Add(30*time.Second)); len(in) > 0 {
			m := load.Mean(in)
			pg.Ran = append(pg.Ran, ranView{JobID: j.ID, Known: float64(m.S), LoadPoint: points([]load.Sample{m}, mem)[0]})
		}
	}
	return pg
}

func neighbours(in []ci.Neighbour, told Told) []neighbour {
	out := make([]neighbour, 0, len(in))
	for _, n := range in {
		i := told(n.ProjectID, n.PipelineID)
		v := neighbour{PipelineID: n.PipelineID, Project: n.Project, Title: i.Title, By: i.By, Jobs: n.Jobs, S: n.S}
		if i.MR != nil {
			v.Title, v.MR = i.MR.Title, i.MR.IID
		}
		out = append(out, v)
	}
	return out
}

func waitOf(j ci.PipelineJob, w ci.Wait, gitlab string, told Told) waitView {
	v := waitView{JobID: j.ID, Host: j.Host, S: w.S, Slots: w.Slots, Limit: w.Limit, FullS: w.FullS, LimitS: w.LimitS, FreeS: w.FreeS, Ahead: w.Ahead, Later: w.Later, Why: w.Why}
	for i, h := range w.Holders {
		if i >= maxHolders {
			v.More++
			v.MoreS += h.HeldS
			continue
		}
		v.Holders = append(v.Holders, holderView{ID: h.ID, PipelineID: h.PipelineID, Name: told(h.ProjectID, h.PipelineID).Jobs[h.ID].Name, Link: gitlabPath(gitlab, h.Project, "jobs", h.ID), Project: h.Project, Runner: h.Runner, Status: h.Status, HeldS: h.HeldS,
			From: h.From.Sub(j.Queued).Seconds(), To: h.To.Sub(j.Queued).Seconds(), Same: h.Same})
	}
	return v
}

// recentView is a job that ran in the last hour, for the picture of the slots.
type recentView struct {
	ID, PipelineID   int64
	Name, Project    string
	Failed, Canceled bool
	From, To         int64 // unix time; a running job ends now
	WaitS            float64
	Running          bool
}

type runningView struct {
	ID, PipelineID  int64
	Name            string
	Link            string
	Project, Runner string
	RunS            float64
	WaitS           float64
}

type mountView struct {
	Mount      string
	Used, Size int64
	Free       int64
	Pct        float64
}

type limitView struct {
	Name  string
	Limit int
	Busy  int
}

// ServerView is one host now.
type ServerView struct {
	Host     string
	Pulse    bool    // it reports every minute
	Fresh    bool    // and did in the last few
	AgeS     float64 // since it was last heard, by pulse or scan
	Cores    int
	CPUModel string
	MemB     int64
	SwapB    int64
	OS       string
	Kernel   string
	UpS      float64
	Now      *LoadPoint
	Mem      int64
	Procs    []load.Proc
	Slots    int
	Running  []runningView
	Recent   []recentView
	Limits   []limitView
	Waiting  int64 // jobs GitLab had for the runner when it last took one, that one not counted
	TakenS   float64
	LastEndS float64 // since the last job ended, -1 without one
	Jobs24   int
	Failed24 int
	WaitS24  float64
	Disks    []mountView
	Points   []LoadPoint
	Since    *time.Time
	Notes    []string
}

// ServersPage is every host now, the busiest first.
type ServersPage struct {
	Servers []ServerView
	Hours   int
	From    time.Time
	To      time.Time
}

// Servers builds it for one host (only set) or all, with the load of the last hours.
func Servers(hd []ci.HostData, lives map[string]Live, now time.Time, gitlab, only string, hours int, samples Samples, told Told) ServersPage {
	if hours != 24 && hours != 7*24 {
		hours = 1
	}
	window := time.Duration(hours) * time.Hour
	step := map[int]time.Duration{1: time.Minute, 24: 10 * time.Minute, 7 * 24: time.Hour}[hours]
	pg := ServersPage{Servers: []ServerView{}, Hours: hours, From: now.Add(-window), To: now}
	for _, h := range hd {
		if only != "" && h.Name != only {
			continue
		}
		pg.Servers = append(pg.Servers, serverOf(h, lives[h.Name], now, gitlab, told, func(mem int64) []LoadPoint {
			return points(load.Thin(samples(h.Name, now.Add(-window), now), step), mem)
		}))
	}
	busy := func(s ServerView) float64 {
		n := float64(len(s.Running)) * 1000
		if s.Now != nil {
			n += s.Now.CPU
		}
		return n
	}
	sort.SliceStable(pg.Servers, func(i, j int) bool {
		if a, b := busy(pg.Servers[i]), busy(pg.Servers[j]); a != b {
			return a > b
		}
		return pg.Servers[i].Host < pg.Servers[j].Host
	})
	return pg
}

func serverOf(h ci.HostData, l Live, now time.Time, gitlab string, told Told, series func(mem int64) []LoadPoint) ServerView {
	v := ServerView{Host: h.Name, Pulse: !l.At.IsZero(), Fresh: l.Fresh, Slots: h.SlotsOf(), LastEndS: -1, Running: []runningView{}, Recent: []recentView{}}
	heard := l.At
	if h.Snap != nil {
		if t := h.Snap.SeenAt(); t.After(heard) {
			heard = t
		}
		for _, d := range h.Snap.Disks {
			if d.Size > 0 {
				v.Disks = append(v.Disks, mountView{d.Mount, d.Used, d.Size, d.Free, share(d.Used, d.Used+d.Free)})
			}
		}
	}
	v.AgeS = max(0, now.Sub(heard).Seconds())
	if f := l.Facts; f.Cores > 0 {
		v.Cores, v.CPUModel, v.MemB, v.SwapB, v.OS, v.Kernel = f.Cores, f.CPU, f.Mem, f.Swap, f.OS, f.Kernel
		if !f.Boot.IsZero() {
			v.UpS = now.Sub(f.Boot).Seconds()
		}
	}
	if l.Last != nil && l.Fresh {
		p := points([]load.Sample{*l.Last}, v.MemB)[0]
		v.Now, v.Mem, v.Procs = &p, l.Last.Mem, l.Procs
	}
	if !l.Since.IsZero() {
		v.Since = &l.Since
	}
	for _, n := range []string{l.JobsNote, l.LoadNote} {
		if n != "" {
			v.Notes = append(v.Notes, n)
		}
	}
	busy := map[string]int{}
	var last time.Time
	took := func(t time.Time, size int64) {
		if t.After(last) {
			last, v.Waiting = t, max(0, size-1)
		}
	}
	for _, t := range h.Running {
		if ended(h.Jobs, t) {
			continue
		}
		name := t.RunnerName
		if name == "" {
			name = t.Runner
		}
		busy[name]++
		v.Running = append(v.Running, runningView{ID: t.ID, PipelineID: t.PipelineID, Name: told(t.ProjectID, t.PipelineID).Jobs[t.ID].Name, Link: gitlabPath(gitlab, t.Project, "jobs", t.ID), Project: t.Project, Runner: name,
			RunS: max(0, now.Sub(t.Time).Seconds()), WaitS: t.QueueS})
		v.Recent = append(v.Recent, recentView{ID: t.ID, PipelineID: t.PipelineID, Name: told(t.ProjectID, t.PipelineID).Jobs[t.ID].Name, Project: t.Project, From: t.Time.Unix(), To: now.Unix(), WaitS: t.QueueS, Running: true})
		took(t.Time, t.QueueSize)
	}
	for _, j := range h.Jobs {
		if age := now.Sub(j.Time).Seconds(); v.LastEndS < 0 || age < v.LastEndS {
			v.LastEndS = max(0, age)
		}
		if j.QueueKnown {
			took(j.Start(), j.QueueSize)
		}
		if now.Sub(j.Time) <= time.Hour {
			v.Recent = append(v.Recent, recentView{ID: j.ID, PipelineID: j.PipelineID, Name: told(j.ProjectID, j.PipelineID).Jobs[j.ID].Name, Project: j.Project, Failed: j.Failed(), Canceled: j.Canceled(),
				From: j.Start().Unix(), To: j.Time.Unix(), WaitS: j.QueueS})
		}
		if now.Sub(j.Time) <= 24*time.Hour {
			v.Jobs24++
			v.WaitS24 += j.QueueS
			if j.Failed() {
				v.Failed24++
			}
		}
	}
	if !last.IsZero() {
		v.TakenS = max(0, now.Sub(last).Seconds())
	}
	if h.Snap != nil && h.Snap.Runner != nil {
		for _, r := range h.Snap.Runner.Runners {
			v.Limits = append(v.Limits, limitView{r.Name, r.Limit, busy[r.Name]})
		}
	}
	v.Points = series(v.MemB)
	return v
}

func ended(js []jobs.Job, t jobs.Taken) bool {
	for i := len(js) - 1; i >= 0; i-- {
		if js[i].ID == t.ID {
			return true
		}
	}
	return false
}
