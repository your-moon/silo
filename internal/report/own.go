package report

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

// ui_projects limits what the pages name to a team's own projects. It is done here, once, to what the pages are built
// from: a page cannot name what it was never given.

const (
	otherJob   = "another team's job"
	otherData  = "another team's data"
	otherOwner = "another team"
	otherText  = "(about another team's data)"
)

var projectInName = regexp.MustCompile(`project-(\d+)`)

// Own is the view of one team. A nil Own shows everything.
type Own struct {
	shows   func(string) bool
	ids     map[int64]string // project id to path, from whatever named both
	needles []string         // lowercased paths of the other projects, to find them in free text
}

// NewOwn takes the rule and every project the server knows of: the jobs on record and any other path.
func NewOwn(shows func(string) bool, hd []ci.HostData, paths []string) *Own {
	o := &Own{shows: shows, ids: map[int64]string{}}
	other := map[string]bool{}
	see := func(id int64, path string) {
		if path == "" {
			return
		}
		if id > 0 {
			o.ids[id] = path
		}
		if strings.Contains(path, "/") && !shows(path) {
			other[strings.ToLower(path)] = true
		}
	}
	for _, p := range paths {
		see(0, p)
	}
	for _, h := range hd {
		for _, j := range h.Jobs {
			see(j.ProjectID, j.Project)
		}
		for _, j := range h.Running {
			see(j.ProjectID, j.Project)
		}
	}
	for p := range other {
		o.needles = append(o.needles, p)
	}
	return o
}

// Shows says a project may be named. One whose path nobody has said is not.
func (o *Own) Shows(path string) bool { return o == nil || path != "" && o.shows(path) }

func (o *Own) job(id int64, path string) bool {
	if path == "" {
		path = o.ids[id]
	}
	return o.Shows(path)
}

func (o *Own) mentions(s string) bool {
	l := strings.ToLower(s)
	if slices.ContainsFunc(o.needles, func(n string) bool { return strings.Contains(l, n) }) {
		return true
	}
	for _, m := range projectInName.FindAllStringSubmatch(l, -1) {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		if !o.Shows(o.ids[id]) {
			return true
		}
	}
	return false
}

// Text is a line of free text, or a note that it was about somebody else.
func (o *Own) Text(s string) string {
	if o == nil || !o.mentions(s) {
		return s
	}
	return otherText
}

func (o *Own) texts(in []string) []string {
	var out []string
	for _, s := range in {
		out = append(out, o.Text(s))
	}
	return out
}

// Anon keeps every job, so slots stay taken and lines stay as long, but strips the others' of who they are.
func (o *Own) Anon(hd []ci.HostData) []ci.HostData {
	if o == nil {
		return hd
	}
	// A made-up id per job: the same in the running and the finished list, and nothing of the real one.
	ids := map[int64]int64{}
	hide := func(id int64) int64 {
		if ids[id] == 0 {
			ids[id] = -int64(len(ids) + 1)
		}
		return ids[id]
	}
	out := slices.Clone(hd)
	for i := range out {
		out[i].Jobs, out[i].Running = slices.Clone(out[i].Jobs), slices.Clone(out[i].Running)
		for k, j := range out[i].Jobs {
			if !o.job(j.ProjectID, j.Project) {
				j.ID, j.ProjectID, j.PipelineID, j.Project = hide(j.ID), 0, 0, otherJob
				out[i].Jobs[k] = j
			}
		}
		for k, j := range out[i].Running {
			if !o.job(j.ProjectID, j.Project) {
				j.ID, j.ProjectID, j.PipelineID, j.Project = hide(j.ID), 0, 0, otherJob
				out[i].Running[k] = j
			}
		}
	}
	return out
}

// Only drops the others altogether, for the tables that count and name jobs and caches.
func (o *Own) Only(hd []ci.HostData) []ci.HostData {
	if o == nil {
		return hd
	}
	out := slices.Clone(hd)
	for i := range out {
		out[i].Jobs = slices.DeleteFunc(slices.Clone(out[i].Jobs), func(j jobs.Job) bool { return !o.job(j.ProjectID, j.Project) })
		out[i].Running = slices.DeleteFunc(slices.Clone(out[i].Running), func(j jobs.Taken) bool { return !o.job(j.ProjectID, j.Project) })
		if out[i].Snap != nil {
			out[i].Snap = o.snapshot(out[i].Snap, false, map[string]string{})
		}
	}
	return out
}

func (o *Own) theirs(it scan.Item) bool {
	if strings.Contains(it.Owner, "/") {
		if !o.Shows(it.Owner) {
			return true
		}
	} else if id, _ := strconv.ParseInt(scan.ProjectID(it), 10, 64); id > 0 && !o.Shows(o.ids[id]) {
		return true
	}
	return slices.ContainsFunc(append([]string{it.Name, it.Path, it.Ref, it.Builder, it.Identity}, it.Tags...), o.mentions)
}

// item is it as the team may see it: its own, or a size without a name. made gives the stand-ins the same id in every
// snapshot, so growth is still measured.
func (o *Own) item(it scan.Item, made map[string]string) (scan.Item, bool) {
	if o.theirs(it) {
		if made[it.ID] == "" {
			made[it.ID] = "other-" + strconv.Itoa(len(made)+1)
		}
		return scan.Item{ID: made[it.ID], Name: otherData, Owner: otherOwner, Kind: it.Kind, Sub: it.Sub, Size: it.Size, Mount: it.Mount,
			LastUsed: it.LastUsed, MeasuredAt: it.MeasuredAt, InUse: it.InUse, Dangling: it.Dangling, Shared: it.Shared, Unmeasured: it.Unmeasured, Reused: it.Reused}, false
	}
	// A directory of checkouts may hold several teams' work.
	it.Checkouts = slices.DeleteFunc(slices.Clone(it.Checkouts), func(c scan.Checkout) bool {
		path := c.Path
		if slot, rest, ok := strings.Cut(path, "/"); ok && strings.Trim(slot, "0123456789") == "" {
			path = rest
		}
		return !o.Shows(path) && !o.Shows(c.Path)
	})
	return it, true
}

// snapshot is a copy with the others' items anonymous (keep) or gone, and every text cleared of them.
func (o *Own) snapshot(in *scan.Snapshot, keep bool, made map[string]string) *scan.Snapshot {
	if in == nil {
		return nil
	}
	s := *in
	s.Items = nil
	for _, it := range in.Items {
		if v, mine := o.item(it, made); mine || keep {
			s.Items = append(s.Items, v)
		}
	}
	s.Warns, s.JobsNote = o.texts(in.Warns), o.Text(in.JobsNote)
	if !keep {
		s.Evictions = slices.DeleteFunc(slices.Clone(in.Evictions), func(e scan.Eviction) bool {
			id, _ := strconv.ParseInt(e.ProjectID, 10, 64)
			return id > 0 && !o.Shows(o.ids[id]) || strings.Contains(e.Owner, "/") && !o.Shows(e.Owner) || o.mentions(e.Name) || o.mentions(e.Path)
		})
		s.Prewarm = slices.DeleteFunc(slices.Clone(in.Prewarm), func(e scan.PrewarmEntry) bool { return o.mentions(e.Image) || o.mentions(e.Detail) })
	}
	if a := in.LastApply; a != nil {
		c := *a
		c.Actions = nil // lines that name items, also ones no longer on record: only the counts stay
		s.LastApply = &c
	}
	if a := in.LastCheck; a != nil {
		c := *a
		c.Detail = o.Text(c.Detail)
		s.LastCheck = &c
	}
	if a := in.Agent; a != nil {
		c := *a
		c.ConfigNote, c.ConfigError, c.SandboxProblems = o.Text(c.ConfigNote), o.Text(c.ConfigError), o.texts(c.SandboxProblems)
		s.Agent = &c
	}
	if d := in.DB; d != nil {
		c := *d
		c.Note = o.Text(c.Note)
		c.Templates = slices.DeleteFunc(slices.Clone(d.Templates), func(t scan.DBTemplate) bool { return !o.Shows(t.Project) })
		c.Leases = slices.DeleteFunc(slices.Clone(d.Leases), func(l scan.DBLease) bool { return !o.Shows(l.Project) })
		c.Projects = slices.DeleteFunc(slices.Clone(d.Projects), func(p scan.DBProject) bool { return !o.Shows(p.Project) })
		s.DB = &c
	}
	return &s
}

// Host is one host's disks with the others' data as sizes without names: the totals stay whole and true.
func (o *Own) Host(h *insight.Host) *insight.Host {
	if o == nil {
		return h
	}
	c, made := *h, map[string]string{}
	c.Snap, c.Prev, c.Week = o.snapshot(h.Snap, true, made), o.snapshot(h.Prev, true, made), o.snapshot(h.Week, true, made)
	c.Owners = nil
	var rest insight.OwnerInfo
	rest.Owner = otherOwner
	for _, w := range h.Owners {
		if strings.Contains(w.Owner, "/") && !o.Shows(w.Owner) || o.mentions(w.Owner) {
			rest.Total += w.Total
			continue
		}
		c.Owners = append(c.Owners, w)
	}
	if rest.Total > 0 {
		c.Owners = append(c.Owners, rest)
	}
	hidden := func(s string) bool {
		if o.mentions(s) {
			return true
		}
		for _, w := range h.Owners {
			if strings.Contains(w.Owner, "/") && !o.Shows(w.Owner) && strings.Contains(s, w.Owner) {
				return true
			}
		}
		return false
	}
	c.Alerts = slices.Clone(h.Alerts)
	for i, a := range c.Alerts {
		if hidden(a.Message) || hidden(a.Key) {
			c.Alerts[i] = alerts.Alert{Host: a.Host, Key: a.Host + "/other", Level: a.Level, Message: "an alert about another team's data"}
		}
	}
	picks := func(in []plan.Candidate) []plan.Candidate {
		out := slices.Clone(in)
		for i, p := range out {
			if v, mine := o.item(p.Item, made); !mine {
				out[i].Item, out[i].Why, out[i].Cutoff = v, "", 0
			} else {
				out[i].Item = v
			}
		}
		return out
	}
	c.Plan.Disks = slices.Clone(h.Plan.Disks)
	for i, d := range c.Plan.Disks {
		c.Plan.Disks[i].Picked, c.Plan.Disks[i].Commands = picks(d.Picked), nil
		c.Plan.Disks[i].Protected = slices.Clone(d.Protected)
		for k, e := range d.Protected {
			c.Plan.Disks[i].Protected[k].Item, _ = o.item(e.Item, made)
		}
	}
	c.Plan.Unassigned = nil
	c.Plan.Budgets = nil
	for _, b := range h.Plan.Budgets {
		if strings.Contains(b.Owner, "/") && !o.Shows(b.Owner) || o.mentions(b.Owner) {
			continue
		}
		b.Picked, b.Commands = picks(b.Picked), nil
		c.Plan.Budgets = append(c.Plan.Budgets, b)
	}
	return &c
}

// Memo keeps the skipped steps of the team's projects.
func (o *Own) Memo(in []memo.Stats) []memo.Stats {
	if o == nil {
		return in
	}
	return slices.DeleteFunc(slices.Clone(in), func(m memo.Stats) bool { return !o.Shows(m.Label) })
}

// BuildCacheProjects keeps the build cache of the team's projects. A namespace whose project nobody has named is not
// shown: it may be another team's.
func (o *Own) BuildCacheProjects(in []buildcache.ProjectStats) []buildcache.ProjectStats {
	if o == nil {
		return in
	}
	return slices.DeleteFunc(slices.Clone(in), func(p buildcache.ProjectStats) bool {
		id, _ := namespaceProject(p.Namespace)
		return !o.Shows(o.ids[id])
	})
}

// AutoCancel keeps only recent actions for projects the team may see, and scrubs any other project name from LastError.
func (o *Own) AutoCancel(in gitlab.AutoCancelStats) gitlab.AutoCancelStats {
	if o == nil {
		return in
	}
	in.LastError = o.Text(in.LastError)
	in.Recent = slices.DeleteFunc(slices.Clone(in.Recent), func(a gitlab.CancelAction) bool {
		return !o.Shows(a.Project)
	})
	return in
}
