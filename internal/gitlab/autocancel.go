package gitlab

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Two pipelines often do the same work: GitLab starts one for the push and one for the merge request of the same
// commit, and an older pipeline of a merge request goes on after a newer commit. The AutoCanceler finds the redundant
// one and cancels it. Whatever it cannot read or is not sure of stays running.

// The modes of a rule.
const (
	ModeOff     = "off"
	ModeObserve = "observe" // say what would be canceled, cancel nothing
	ModeAuto    = "auto"
)

const (
	cancelPause    = 10 * time.Minute // after GitLab refused a cancel: the next one would be refused as well
	attemptedFor   = 24 * time.Hour   // a pipeline is attempted once in this time
	refusedFor     = 5 * time.Minute  // a pipeline a guard holds is not looked at again for this long
	cancelProjects = 30               // projects asked about in one round, those asked longest ago first
	cancelLooks    = 20               // candidates looked at closely in one round
	keepRecent     = 10
	childDepth     = 3 // pipelines started by pipelines are followed this far
)

// AutoCancelRule is auto_cancel of fleet.yaml with its defaults filled in.
type AutoCancelRule struct {
	Mode             string
	SameCommitPushMR bool
	SupersededMR     bool
	ProtectBranches  []string // path.Match patterns
	ProtectJobs      []string // parts of job names, in any case
	MinAge           time.Duration
}

// JobState is one job of a pipeline, or of a pipeline it started.
type JobState struct {
	Name, Status string
	StartedAt    time.Time // zero: it never started
}

// PipelineState is what the decision about one pipeline needs.
type PipelineState struct {
	ProjectID, ID            int64
	Project                  string // full path
	Source, Ref, SHA, Status string
	CreatedAt                time.Time

	// The rest is read from GitLab only for a pipeline that may be canceled. Without Checked none of it is known and
	// the pipeline is never picked.
	Checked       bool
	Tag           bool
	DefaultBranch string // of the project
	MRBranch      string // the branch the merge request merges
	InOpenMR      bool   // the merge request is open and GitLab lists the pipeline under it
	Jobs          []JobState
}

// CancelCandidate is a pipeline that does the work of another one.
type CancelCandidate struct {
	ProjectID, PipelineID int64
	Project               string
	KeepID                int64 // the pipeline that makes it redundant
	Reason                string
}

// CancelAction is one candidate that was acted on.
type CancelAction struct {
	Time       time.Time
	Project    string
	ProjectID  int64
	PipelineID int64
	Reason     string
	DryRun     bool // observe: nothing was canceled
}

// AutoCancelStats counts since the server started. It names projects whatever ui_projects says: a page has to leave
// out the ones it may not name.
type AutoCancelStats struct {
	Mode        string
	Canceled    int
	WouldCancel int
	// SavedS estimates the runner time not spent on canceled and would-be canceled pipelines: for each job that had not
	// ended, how long it usually takes less how long it ran. A job without a history counts as nothing.
	SavedS    float64
	LastError string
	Recent    []CancelAction // newest first
}

func activeStatus(s string) bool { return s == "running" || s == "pending" || s == "created" }

// mrRef is the merge request a ref such as refs/merge-requests/12/head names. A merge train's pipeline has none: it
// decides about a merge, so it neither replaces another pipeline nor is replaced.
func mrRef(ref string) int64 {
	rest, ok := strings.CutPrefix(ref, "refs/merge-requests/")
	if !ok {
		return 0
	}
	iid, kind, _ := strings.Cut(rest, "/")
	if kind != "head" && kind != "merge" {
		return 0
	}
	n, _ := strconv.ParseInt(iid, 10, 64)
	return max(n, 0)
}

func (p PipelineState) ofMR() int64 {
	if p.Source != "merge_request_event" {
		return 0
	}
	return mrRef(p.Ref)
}

// overlap is a pipeline and the one that makes it redundant.
type overlap struct {
	drop, keep PipelineState
	reason     string
}

// overlaps applies the two rules to the active pipelines, and no guard but the one on the source: only a push and a
// merge request pipeline can be redundant, so one that a schedule, a person or another pipeline started never is.
func overlaps(cfg AutoCancelRule, pipelines []PipelineState) []overlap {
	type commit struct {
		project int64
		sha     string
	}
	type request struct{ project, iid int64 }
	ofCommit, ofMR := map[commit]PipelineState{}, map[request]PipelineState{} // the newest one of each
	for _, p := range pipelines {
		iid := p.ofMR()
		if iid == 0 || !activeStatus(p.Status) {
			continue
		}
		if k := (commit{p.ProjectID, p.SHA}); p.SHA != "" && p.ID > ofCommit[k].ID {
			ofCommit[k] = p
		}
		if k := (request{p.ProjectID, iid}); p.ID > ofMR[k].ID {
			ofMR[k] = p
		}
	}
	var same, older []overlap
	had := map[int64]bool{}
	for _, p := range pipelines {
		if !activeStatus(p.Status) || had[p.ID] {
			continue
		}
		had[p.ID] = true
		if p.Source == "push" && cfg.SameCommitPushMR {
			if k, ok := ofCommit[commit{p.ProjectID, p.SHA}]; ok {
				same = append(same, overlap{p, k, fmt.Sprintf("same commit as pipeline %d of merge request !%d", k.ID, k.ofMR())})
			}
		}
		if iid := p.ofMR(); iid > 0 && cfg.SupersededMR {
			if k := ofMR[request{p.ProjectID, iid}]; k.ID > p.ID {
				older = append(older, overlap{p, k, fmt.Sprintf("superseded by pipeline %d of merge request !%d", k.ID, iid)})
			}
		}
	}
	by := func(a, b overlap) int { return cmp.Compare(a.drop.ID, b.drop.ID) }
	slices.SortFunc(same, by)
	slices.SortFunc(older, by)
	return append(same, older...)
}

// protectedBranch says a pattern matches the branch or a folder it is in, in any case: release/* also covers
// release/1/2. A pattern that cannot be read protects everything.
func protectedBranch(patterns []string, branch string) bool {
	branch = strings.ToLower(branch)
	for _, pat := range patterns {
		for at := branch; ; at = at[:strings.LastIndexByte(at, '/')] {
			if ok, err := path.Match(strings.ToLower(pat), at); ok || err != nil {
				return true
			}
			if !strings.Contains(at, "/") {
				break
			}
		}
	}
	return false
}

// tooEarly are the guards that need no further question to GitLab.
func tooEarly(cfg AutoCancelRule, p PipelineState, now time.Time) bool {
	return p.CreatedAt.IsZero() || now.Sub(p.CreatedAt) < cfg.MinAge
}

// guarded says why a pipeline must not be canceled, empty when it may be.
func guarded(cfg AutoCancelRule, p PipelineState, now time.Time) string {
	branch := p.Ref
	if p.ofMR() > 0 {
		branch = p.MRBranch
	}
	switch {
	case !p.Checked:
		return "not read from GitLab"
	case tooEarly(cfg, p, now):
		return "too young"
	case p.Tag || strings.HasPrefix(p.Ref, "refs/tags/"):
		return "a tag"
	case p.DefaultBranch == "" || branch == "":
		return "its branch is not known"
	case branch == p.DefaultBranch || protectedBranch(cfg.ProtectBranches, branch):
		return "a protected branch"
	}
	for _, j := range p.Jobs {
		if protectedJob(cfg.ProtectJobs, j) {
			return "a protected job"
		}
	}
	return ""
}

// protectedJob says the job is one that must not be cut off, and that it ran, runs, is about to or waits for a person.
// Only one that has not had its turn yet, or never will, leaves its pipeline free to be canceled.
func protectedJob(names []string, j JobState) bool {
	switch j.Status {
	case "created", "skipped", "canceled":
		if j.StartedAt.IsZero() {
			return false
		}
	}
	name := strings.ToLower(j.Name)
	return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(name, strings.ToLower(n)) })
}

// PickRedundant names the pipelines that may be canceled because another active one does their work: the push pipeline
// of a commit that also has a merge request pipeline, and every pipeline of an open merge request but the newest. Each
// is named once, and none that a guard holds. It decides whatever the mode is, except off, and asks nothing.
func PickRedundant(cfg AutoCancelRule, pipelines []PipelineState, now time.Time) []CancelCandidate {
	if cfg.Mode != ModeObserve && cfg.Mode != ModeAuto {
		return nil
	}
	var out []CancelCandidate
	for _, o := range overlaps(cfg, pipelines) {
		if o.drop.ofMR() > 0 && (!o.drop.InOpenMR || !o.keep.InOpenMR) {
			continue
		}
		if guarded(cfg, o.drop, now) != "" {
			continue
		}
		out = append(out, CancelCandidate{ProjectID: o.drop.ProjectID, PipelineID: o.drop.ID, Project: o.drop.Project, KeepID: o.keep.ID, Reason: o.reason})
	}
	return out
}

// AutoCanceler looks for redundant pipelines and cancels them through the address and token of its Reader.
type AutoCanceler struct {
	Reader  *Reader
	Log     *slog.Logger                             // may be nil
	Typical func(projectID int64) map[string]float64 // seconds a job usually takes, by name; may be nil

	round sync.Mutex // one Round at a time; it guards nextLook and asked

	nextLook map[string]time.Time // pipelines not to look at before then
	asked    map[int64]time.Time  // when each project was last asked about

	mu        sync.Mutex
	stats     AutoCancelStats
	cancelErr string    // why the last cancel failed
	paused    time.Time // no cancel before then
}

// Stats is safe to call at any time. A nil AutoCanceler is off.
func (a *AutoCanceler) Stats() AutoCancelStats {
	if a == nil {
		return AutoCancelStats{Mode: ModeOff}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.stats
	out.Mode = cmp.Or(out.Mode, ModeOff)
	out.LastError = cmp.Or(a.cancelErr, out.LastError)
	out.Recent = slices.Clone(out.Recent)
	return out
}

// Round looks once at the projects and acts on what is redundant in them. After a refused cancel it asks nothing until
// the pause is over.
func (a *AutoCanceler) Round(ctx context.Context, cfg AutoCancelRule, projects []Project) error {
	a.round.Lock()
	defer a.round.Unlock()
	now := a.Reader.Now()
	a.mu.Lock()
	a.stats.Mode = cfg.Mode
	if cfg.Mode != ModeAuto { // nothing is sent, so what was refused before no longer matters
		a.cancelErr, a.paused = "", time.Time{}
	}
	paused := now.Before(a.paused)
	a.mu.Unlock()
	if paused {
		return nil
	}
	var err error
	if cfg.Mode == ModeObserve || cfg.Mode == ModeAuto {
		err = a.look(ctx, cfg, projects, now)
	}
	if ctx.Err() != nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stats.LastError = ""
	if err != nil {
		a.stats.LastError = err.Error()
	}
	return err
}

func (a *AutoCanceler) look(ctx context.Context, cfg AutoCancelRule, projects []Project, now time.Time) error {
	if len(projects) == 0 || !cfg.SameCommitPushMR && !cfg.SupersededMR {
		return nil
	}
	base := strings.TrimRight(a.Reader.Base(), "/")
	if err := usable(base); err != nil {
		return err
	}
	token, err := a.Reader.Token()
	if err != nil || token == "" {
		return errors.New("the GitLab token cannot be read") // not the error itself: it names the file
	}
	if a.nextLook == nil {
		a.nextLook = map[string]time.Time{}
	}
	maps.DeleteFunc(a.nextLook, func(_ string, t time.Time) bool { return !now.Before(t) })

	was := a.asked
	a.asked = map[int64]time.Time{}
	for _, p := range projects {
		a.asked[p.ID] = was[p.ID]
	}
	turn := slices.Clone(projects)
	slices.SortStableFunc(turn, func(x, y Project) int { return a.asked[x.ID].Compare(a.asked[y.ID]) })
	looks := 0
	for _, p := range turn[:min(len(turn), cancelProjects)] {
		more, err := a.project(ctx, cfg, base, token, p, now, &looks)
		if err != nil {
			return err
		}
		if !more {
			return nil // the project goes first next time
		}
		a.asked[p.ID] = now
	}
	return nil
}

// project acts on one project. more is false when the round has to end here.
func (a *AutoCanceler) project(ctx context.Context, cfg AutoCancelRule, base, token string, p Project, now time.Time, looks *int) (more bool, err error) {
	at := fmt.Sprintf("%s/api/v4/projects/%d", base, p.ID)
	var listed []struct {
		ID                       int64
		Source, Ref, SHA, Status string
		CreatedAt                time.Time `json:"created_at"`
	}
	// The newest hundred, whatever their status: one question instead of one per status.
	if _, err := a.Reader.get(ctx, at+"/pipelines?per_page=100", token, &listed); err != nil {
		if errors.Is(err, errHidden) {
			return true, nil
		}
		return false, err
	}
	states := make([]PipelineState, 0, len(listed))
	for _, l := range listed {
		states = append(states, PipelineState{ProjectID: p.ID, Project: p.Path, ID: l.ID, Source: l.Source, Ref: l.Ref, SHA: l.SHA, Status: l.Status, CreatedAt: l.CreatedAt})
	}
	mrs := map[int64]openMR{}
	for _, o := range overlaps(cfg, states) {
		id := key(p.ID, o.drop.ID)
		attempt := id + " " + cfg.Mode // what observe named may still be canceled once the mode is auto
		if tooEarly(cfg, o.drop, now) || now.Before(a.nextLook[id]) || now.Before(a.nextLook[attempt]) {
			continue
		}
		if *looks++; *looks > cancelLooks {
			return false, nil
		}
		// The list may be some moments old, and a deploy job may have started since. So both pipelines are read again,
		// the one to cancel last and right before it is canceled.
		keep, drop, err := a.confirm(ctx, at, token, o, mrs)
		if errors.Is(err, errHidden) || errors.Is(err, errUnsure) {
			a.nextLook[id] = now.Add(refusedFor)
			continue
		}
		if err != nil {
			return false, err
		}
		picked := PickRedundant(cfg, []PipelineState{keep, drop}, now)
		if len(picked) == 0 {
			a.nextLook[id] = now.Add(refusedFor)
			continue
		}
		a.nextLook[attempt] = now.Add(attemptedFor)
		if !a.act(ctx, cfg, base, token, picked[0], drop, now) {
			return false, nil
		}
	}
	return true, nil
}

// act cancels one pipeline, or only says so. It is false when no other should be tried in this round.
func (a *AutoCanceler) act(ctx context.Context, cfg AutoCancelRule, base, token string, c CancelCandidate, p PipelineState, now time.Time) bool {
	dry := cfg.Mode != ModeAuto
	if !dry {
		if err := a.CancelPipeline(ctx, base, token, c.ProjectID, c.PipelineID); errors.Is(err, errEnded) {
			return true
		} else if err != nil {
			if ctx.Err() == nil {
				a.failed(err, c, now)
			}
			return false
		}
	}
	saved := a.saved(p, now)
	a.mu.Lock()
	if dry {
		a.stats.WouldCancel++
	} else {
		a.stats.Canceled++
		a.cancelErr = ""
	}
	a.stats.SavedS += saved
	a.stats.Recent = append([]CancelAction{{Time: now, Project: c.Project, ProjectID: c.ProjectID, PipelineID: c.PipelineID, Reason: c.Reason, DryRun: dry}},
		a.stats.Recent[:min(len(a.stats.Recent), keepRecent-1)]...)
	a.mu.Unlock()
	if a.Log != nil {
		a.Log.Info("redundant_pipeline", "request_id", "none", "project_id", c.ProjectID, "pipeline_id", c.PipelineID, "kept_pipeline_id", c.KeepID,
			"reason", c.Reason, "dry_run", dry, "saved_s", saved)
	}
	return true
}

// failed keeps why a cancel failed. When GitLab would refuse the next one as well, all of them pause.
func (a *AutoCanceler) failed(err error, c CancelCandidate, now time.Time) {
	pause := errors.Is(err, errScope) || errors.Is(err, errToken) || errors.Is(err, errBusy)
	a.mu.Lock()
	a.cancelErr = err.Error()
	if pause {
		a.paused = now.Add(cancelPause)
	}
	a.mu.Unlock()
	if a.Log != nil {
		a.Log.Warn("pipeline_cancel_failed", "request_id", "none", "project_id", c.ProjectID, "pipeline_id", c.PipelineID, "error", err, "paused", pause)
	}
}

// saved estimates the time the jobs of a pipeline would still have taken.
func (a *AutoCanceler) saved(p PipelineState, now time.Time) float64 {
	if a.Typical == nil {
		return 0
	}
	usual, sum := a.Typical(p.ProjectID), 0.0
	for _, j := range p.Jobs {
		if !activeStatus(j.Status) {
			continue
		}
		left := usual[j.Name]
		if !j.StartedAt.IsZero() {
			left -= now.Sub(j.StartedAt).Seconds()
		}
		sum += max(left, 0)
	}
	return sum
}

var (
	errUnsure = errors.New("not everything about the pipeline could be read")
	errScope  = errors.New("token lacks api scope to cancel pipelines")
	errBusy   = errors.New("GitLab asks for fewer requests (429)")
	errEnded  = errors.New("the pipeline had ended")
)

// openMR is a merge request that is open, zero when it is not.
type openMR struct {
	branch    string
	pipelines map[int64]bool
}

// confirm reads both pipelines of an overlap again, with everything the guards need.
func (a *AutoCanceler) confirm(ctx context.Context, at, token string, o overlap, mrs map[int64]openMR) (keep, drop PipelineState, err error) {
	keep, drop = o.keep, o.drop
	var project struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err = a.Reader.get(ctx, at, token, &project); err != nil {
		return
	}
	drop.DefaultBranch = project.DefaultBranch
	if iid := drop.ofMR(); iid > 0 {
		mr, ok := mrs[iid]
		if !ok {
			if mr, err = a.openMR(ctx, at, token, iid); err != nil {
				return
			}
			mrs[iid] = mr
		}
		drop.MRBranch, drop.InOpenMR, keep.InOpenMR = mr.branch, mr.pipelines[drop.ID], mr.pipelines[keep.ID]
	}
	if err = a.again(ctx, at, token, &keep); err != nil {
		return
	}
	if err = a.again(ctx, at, token, &drop); err != nil {
		return
	}
	if !activeStatus(keep.Status) || !activeStatus(drop.Status) {
		return // no overlap any more
	}
	drop.Jobs, err = a.jobs(ctx, at, token, drop.ID, childDepth)
	drop.Checked = err == nil
	return
}

// again reads one pipeline itself.
func (a *AutoCanceler) again(ctx context.Context, at, token string, p *PipelineState) error {
	var got struct {
		ID                       int64
		Tag                      *bool
		Source, Ref, SHA, Status string
		CreatedAt                time.Time `json:"created_at"`
	}
	if _, err := a.Reader.get(ctx, fmt.Sprintf("%s/pipelines/%d", at, p.ID), token, &got); err != nil {
		return err
	}
	if got.ID != p.ID || got.Tag == nil {
		return errUnsure
	}
	p.Tag, p.Source, p.Ref, p.SHA, p.Status, p.CreatedAt = *got.Tag, got.Source, got.Ref, got.SHA, got.Status, got.CreatedAt
	return nil
}

// openMR also reads which pipelines belong to the merge request. The ref alone does not tell: in a fork the same
// number may be a merge request of the fork and one of the project it came from.
func (a *AutoCanceler) openMR(ctx context.Context, at, token string, iid int64) (openMR, error) {
	at = fmt.Sprintf("%s/merge_requests/%d", at, iid)
	var mr struct {
		State        string
		SourceBranch string `json:"source_branch"`
	}
	if _, err := a.Reader.get(ctx, at, token, &mr); err != nil {
		return openMR{}, err
	}
	if mr.State != "opened" {
		return openMR{}, nil
	}
	var of []struct{ ID int64 }
	if _, err := a.Reader.get(ctx, at+"/pipelines?per_page=100", token, &of); err != nil {
		return openMR{}, err
	}
	out := openMR{branch: mr.SourceBranch, pipelines: map[int64]bool{}}
	for _, p := range of {
		out.pipelines[p.ID] = true
	}
	return out, nil
}

// jobs are the jobs of a pipeline, retried ones too, and those of the pipelines it started: canceling it cancels its
// children. The jobs themselves come last, so what they say is the newest. When any cannot be read, none are given.
func (a *AutoCanceler) jobs(ctx context.Context, at, token string, pipeline int64, depth int) ([]JobState, error) {
	if depth == 0 {
		return nil, errUnsure
	}
	type job struct {
		Name, Status string
		StartedAt    *time.Time `json:"started_at"`
		Downstream   *struct {
			ID        int64
			ProjectID int64 `json:"project_id"`
		} `json:"downstream_pipeline"`
	}
	var out []JobState
	read := func(what string) (started []job, err error) {
		next := "1"
		for range maxPages {
			var js []job
			h, err := a.Reader.get(ctx, fmt.Sprintf("%s/pipelines/%d/%sper_page=100&page=%s", at, pipeline, what, url.QueryEscape(next)), token, &js)
			if err != nil {
				return nil, err
			}
			for _, j := range js {
				s := JobState{Name: j.Name, Status: j.Status}
				if j.StartedAt != nil {
					s.StartedAt = *j.StartedAt
				}
				out = append(out, s)
				if j.Downstream != nil {
					started = append(started, j)
				}
			}
			if next = h.Get("X-Next-Page"); next == "" {
				return started, nil
			}
		}
		return nil, errUnsure
	}
	children, err := read("bridges?")
	if errors.Is(err, errHidden) { // the name of the same list since GitLab 19.2
		children, err = read("trigger_jobs?")
	}
	if err != nil {
		return nil, err
	}
	for _, c := range children {
		of := at
		if c.Downstream.ProjectID > 0 {
			of = at[:strings.LastIndexByte(at, '/')+1] + strconv.FormatInt(c.Downstream.ProjectID, 10)
		}
		js, err := a.jobs(ctx, of, token, c.Downstream.ID, depth-1)
		if err != nil {
			return nil, err
		}
		out = append(out, js...)
	}
	if _, err := read("jobs?include_retried=true&"); err != nil {
		return nil, err
	}
	return out, nil
}

// CancelPipeline cancels one pipeline. It needs a token with the api scope, which goes to base only: over https, or to
// localhost, and no redirect is followed.
func (a *AutoCanceler) CancelPipeline(ctx context.Context, base, token string, projectID, pipelineID int64) error {
	base = strings.TrimRight(base, "/")
	if err := usable(base); err != nil {
		return err
	}
	if projectID <= 0 || pipelineID <= 0 {
		return errors.New("no such pipeline")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v4/projects/%d/pipelines/%d/cancel", base, projectID, pipelineID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	req.Header.Set("User-Agent", "silo")
	resp, err := a.Reader.client.Do(req)
	if err != nil {
		return errors.New("GitLab cannot be reached")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusForbidden:
		return fmt.Errorf("%w%s", errScope, refusal(token, resp.Body))
	case http.StatusUnauthorized:
		return fmt.Errorf("%w%s", errToken, refusal(token, resp.Body))
	case http.StatusTooManyRequests:
		return errBusy
	default:
		return fmt.Errorf("GitLab answered %d to a cancel%s", resp.StatusCode, refusal(token, resp.Body))
	}
	// GitLab also answers 200 when there was nothing left to cancel.
	var got struct{ Status string }
	if json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&got) == nil && (got.Status == "success" || got.Status == "failed") {
		return errEnded
	}
	return nil
}
