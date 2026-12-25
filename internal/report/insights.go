package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/units"
)

// Rows each table of the insights page shows before it says how many more there are.
const (
	maxLaneRows    = 15
	maxFlakyRows   = 15
	maxCopyRows    = 15
	maxColdRows    = 15
	maxUnownedRows = 20
)

// The kinds of waste, as the page names its sections.
const (
	wasteQueue   = "queue"
	wasteFlaky   = "flaky"
	wasteCopies  = "copies"
	wasteCache   = "cache"
	wasteUnowned = "unowned"
)

// waste is one kind with its size: hours for what costs time, bytes for what costs disk.
type waste struct {
	Key   string
	S     float64
	Bytes int64
	N     int // jobs, commits, evictions or items behind it
}

type busyRunner struct {
	Runner, Host string
	TotalS, P90S float64
	Jobs         int
}

type laneView struct {
	Project, Link, Job string
	Runner, Host       string
	Runs               int
	P50S, P90S         float64
	WaitP50S, WaitP90S float64
	WaitS              float64
}

type flakyView struct {
	Project, Link, Job string
	Flakes, Runs       int
	FlakeRate          float64 // 0 to 1
	WastedS            float64
	ExamplePipelineID  int64
}

type copyView struct {
	Project, Link     string
	Commits           int
	S                 float64
	PushAndMR         bool
	ExamplePipelineID int64
}

type evictedView struct {
	Host      string
	Evictions int
	Bytes     int64
}

type coldView struct{ Project, Link, Host, Kind string }

type unownedView struct {
	Host, Kind, Name string
	Size             int64
}

type autoCancelActionView struct {
	When       string
	Project    string
	PipelineID int64
	Reason     string
	DryRun     bool
}

type autoCancelView struct {
	Mode        string
	Canceled    int
	WouldCancel int
	SavedS      float64
	LastError   string                 `json:",omitempty"`
	Recent      []autoCancelActionView `json:",omitempty"`
}

// InsightsPage is what CI wasted over the week, the largest first, and what to change about it.
type InsightsPage struct {
	Ranked []waste // every kind there is something of
	Named  bool    // jobs have names: else Lanes, Flaky and Copies cannot be known

	Worst     *busyRunner
	Lanes     []laneView
	LanesMore int

	Flaky     []flakyView
	FlakyMore int

	Copies     []copyView
	CopiesMore int

	Evicted   []evictedView
	Cold      []coldView
	ColdMore  int
	Copied    int // caches several hosts keep
	CopyBytes int64

	Unowned     []unownedView
	UnownedMore int
	OwnersYAML  string // rules for the items listed

	AutoCancel *autoCancelView `json:",omitempty"`
}

// first cuts a list to n and says how many it left out.
func first[T any](in []T, n int) ([]T, int) {
	if len(in) <= n {
		return in, 0
	}
	return in[:n], len(in) - n
}

// Insights builds the page. o.CI and changes hold only what the reader may see; own says whether that is one team's,
// and then items nobody owns are left out: whose they are is exactly what is not known.
func Insights(now time.Time, o FleetOpts, changes []ci.Change, told Told, own *Own) InsightsPage {
	in := ci.Wasted(o.CI, changes, told, now, ci.Window, o.Pools)
	pg := InsightsPage{Named: in.Named, Copied: in.Cache.Copied, CopyBytes: in.Cache.CopyBytes}
	if own != nil {
		in.Unowned = nil
	}

	if r := in.Queue.Worst; r != nil {
		pg.Worst = &busyRunner{Runner: r.Runner, Host: r.Host, TotalS: r.TotalS, P90S: r.P90S, Jobs: r.Known}
	}
	lanes, more := first(in.Queue.Lanes, maxLaneRows)
	pg.LanesMore = more
	for _, l := range lanes {
		pg.Lanes = append(pg.Lanes, laneView{Project: l.Project, Link: projLink(o.GitLab, l.ProjectID), Job: l.Job, Runner: l.Runner, Host: l.Host, Runs: l.Runs,
			P50S: l.P50S, P90S: l.P90S, WaitP50S: l.WaitP50S, WaitP90S: l.WaitP90S, WaitS: l.WaitS})
	}
	flakes := 0
	for _, f := range in.Flaky {
		flakes += f.Flakes
	}
	flaky, more := first(in.Flaky, maxFlakyRows)
	pg.FlakyMore = more
	for _, f := range flaky {
		pg.Flaky = append(pg.Flaky, flakyView{Project: f.Project, Link: projLink(o.GitLab, f.ProjectID), Job: f.Job, Flakes: f.Flakes, Runs: f.Runs,
			FlakeRate: f.Rate, WastedS: f.WastedS, ExamplePipelineID: f.ExamplePipelineID})
	}
	commits := 0
	for _, c := range in.Copies {
		commits += c.Commits
	}
	cs, more := first(in.Copies, maxCopyRows)
	pg.CopiesMore = more
	for _, c := range cs {
		pg.Copies = append(pg.Copies, copyView{Project: c.Project, Link: projLink(o.GitLab, c.ProjectID), Commits: c.Commits, S: c.S, PushAndMR: c.PushAndMR, ExamplePipelineID: c.ExamplePipelineID})
	}
	for _, h := range in.Cache.Hosts {
		pg.Evicted = append(pg.Evicted, evictedView(h))
	}
	cold, more := first(in.Cache.Cold, maxColdRows)
	pg.ColdMore = more
	for _, c := range cold {
		pg.Cold = append(pg.Cold, coldView{Project: c.Project, Link: projLink(o.GitLab, c.ProjectID), Host: c.Host, Kind: strings.Join(c.Kinds, " and ")})
	}
	var free int64
	for _, u := range in.Unowned {
		free += u.Size
	}
	items, more := first(in.Unowned, maxUnownedRows)
	pg.UnownedMore = more
	for _, u := range items {
		pg.Unowned = append(pg.Unowned, unownedView{u.Host, u.Kind, u.Name, u.Size})
	}
	pg.OwnersYAML = ownersYAML(items)

	for _, w := range []waste{{wasteQueue, in.Queue.TotalS, 0, in.Queue.Jobs}, {wasteFlaky, in.FlakyS, 0, flakes}, {wasteCopies, in.CopiesS, 0, commits},
		{wasteCache, 0, in.Cache.EvictedBytes, in.Cache.Evictions}, {wasteUnowned, 0, free, len(in.Unowned)}} {
		if w.S >= 1 || w.Bytes > 0 || w.Key == wasteCache && len(pg.Cold)+pg.Copied > 0 {
			pg.Ranked = append(pg.Ranked, w)
		}
	}
	// Time before disk: the two have no common measure, and people wait for the first.
	sort.SliceStable(pg.Ranked, func(i, j int) bool {
		a, b := pg.Ranked[i], pg.Ranked[j]
		if a.S != b.S {
			return a.S > b.S
		}
		return a.Bytes > b.Bytes
	})
	if ac := o.AutoCancel; ac.Mode != "" && ac.Mode != gitlab.ModeOff {
		av := &autoCancelView{Mode: ac.Mode, Canceled: ac.Canceled, WouldCancel: ac.WouldCancel, SavedS: ac.SavedS, LastError: ac.LastError}
		for _, r := range ac.Recent {
			when := "now"
			if age := now.Sub(r.Time); age >= time.Minute {
				when = plan.Age(age) + " ago"
			}
			av.Recent = append(av.Recent, autoCancelActionView{When: when, Project: r.Project, PipelineID: r.PipelineID, Reason: r.Reason, DryRun: r.DryRun})
		}
		pg.AutoCancel = av
	}
	return pg
}

// ownersYAML writes one owner rule per item, or per group of items the same rule takes. The owner is for a person to
// fill in: from then on cleanup may remove the item. Lists of fleet.yaml replace each other, which the text says,
// because a second owners list for a host would drop the rules it has.
func ownersYAML(items []ci.Unowned) string {
	if len(items) == 0 {
		return ""
	}
	type rule struct {
		kind, match string
		hosts       []string
		size        int64
	}
	var rules []*rule
	by := map[string]*rule{}
	for _, u := range items {
		k := u.Kind + " " + u.Match
		r := by[k]
		if r == nil {
			r = &rule{kind: u.Kind, match: u.Match}
			by[k] = r
			rules = append(rules, r)
		}
		r.size += u.Size
		if len(r.hosts) == 0 || r.hosts[len(r.hosts)-1] != u.Host && !strings.Contains(" "+strings.Join(r.hosts, " ")+" ", " "+u.Host+" ") {
			r.hosts = append(r.hosts, u.Host)
		}
	}
	var b strings.Builder
	b.WriteString("# Add these to the end of the owners list these hosts already use: a second list replaces the first.\n")
	b.WriteString("# Once an item has an owner, cleanup may remove it.\nowners:\n")
	for _, r := range rules {
		fmt.Fprintf(&b, "  - kind: %s # %s on %s\n    match: %s\n    owner: CHANGE-ME\n", r.kind, units.Human(r.size), joinHosts(r.hosts), yamlString(r.match))
	}
	return b.String()
}

// yamlString quotes a string for YAML: single quotes, in which a backslash is only that, unless it holds something
// they cannot carry on one line. A JSON string is a YAML string too.
func yamlString(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		b, _ := json.Marshal(s)
		return string(b)
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ---- job names on the job times page ----

const (
	maxNameRows   = 40 // jobs of one project
	maxSlowedRows = 10
)

type jobNameView struct {
	Name                    string
	Jobs, Passed            int
	Failed, Flakes          int
	P50S, P90S              float64
	HasDur                  bool // a run passed
	Recent, Earlier         int  // passing runs behind the two figures below
	RecentP50S, EarlierP50S float64
	Regression              bool
	Note                    string
}

// slowedView is a job that takes longer than it did before the last two days.
type slowedView struct {
	Project, Link, Job, Note string
	By                       float64 // times as long
}

// NameJobs adds what the jobs of each project are called and how each does. hd holds only what the reader may see.
func (pg *JobTimesPage) NameJobs(hd []ci.HostData, told Told, gitlabURL string, now time.Time) {
	js := ci.Named(hd, told, now, ci.Window)
	ids := map[string]int64{}
	for _, j := range js {
		if j.ProjectID > 0 {
			ids[j.Project] = j.ProjectID
		}
	}
	names := ci.JobNames(js, now)
	for i := range pg.Projects {
		p := &pg.Projects[i]
		rows, more := first(names[p.Project], maxNameRows)
		p.NamesMore = more
		for _, r := range rows {
			p.JobNames = append(p.JobNames, jobNameView{Name: r.Name, Jobs: r.Jobs, Passed: r.Passed, Failed: r.Failed, Flakes: r.Flakes, P50S: r.P50S, P90S: r.P90S, HasDur: r.Passed > 0,
				Recent: r.Recent, Earlier: r.Earlier, RecentP50S: r.RecentP50S, EarlierP50S: r.EarlierP50S, Regression: r.Regression, Note: r.Note})
		}
	}
	type cost struct {
		v slowedView
		s float64 // what the slowdown has cost so far
	}
	var all []cost
	for project, rows := range names { // also those the table has no room for
		for _, r := range rows {
			if r.Regression {
				all = append(all, cost{slowedView{Project: project, Link: projLink(gitlabURL, ids[project]), Job: r.Name, Note: r.Note, By: r.RecentP50S / max(r.EarlierP50S, 1)},
					(r.RecentP50S - r.EarlierP50S) * float64(r.Recent)})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].v.Project+" "+all[i].v.Job < all[j].v.Project+" "+all[j].v.Job
	})
	all, pg.SlowedMore = first(all, maxSlowedRows)
	for _, c := range all {
		pg.Slowed = append(pg.Slowed, c.v)
	}
}
