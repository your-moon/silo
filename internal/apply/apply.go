// Package apply acts on a plan: it re-checks every picked item against a
// fresh scan right before acting and runs only what is still eligible. It is
// run by a systemd timer every 5 minutes (silo apply --yes) and by an operator by hand; without confirm it only
// prints what it would do.
package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// Exec performs the deletions. The real one talks to the Docker Engine API and
// the filesystem; tests use a fake.
type Exec interface {
	RemoveImage(ctx context.Context, ref string) error
	RemoveVolume(ctx context.Context, name string) error
	PruneBuildCache(ctx context.Context, untilHours int) error
	RemoveDir(ctx context.Context, path string) error
	// EvictDir deletes only the units of path (direct children, or files) whose
	// newest mtime is at or before cutoff, measured when it runs.
	EvictDir(ctx context.Context, path, mode string, cutoff time.Time) error
}

// Recheck decides whether a picked item may still be removed. fresh is the
// same item in a scan taken just now (nil if it is gone). It reuses the
// plan's own protections and adds "touched since the plan was made".
func Recheck(planned scan.Item, fresh *scan.Item, o plan.Options, allowedPath func(string) bool) string {
	return RecheckCutoff(planned, fresh, 0, o, allowedPath)
}

// RecheckCutoff is Recheck for an evict action that deletes units idle for
// cutoff: the item may have been written to (that is its normal state), so the
// rule is the cutoff itself, measured now, and it must still match something.
func RecheckCutoff(planned scan.Item, fresh *scan.Item, cutoff time.Duration, o plan.Options, allowedPath func(string) bool) string {
	if fresh == nil {
		return "gone: no longer in a fresh scan"
	}
	if fresh.Service != "" || planned.Service != "" {
		return "shared service: measure only"
	}
	if cutoff > 0 {
		if cutoff < o.ProtectRecent {
			return "cutoff " + plan.Age(cutoff) + " is inside protect-recent"
		}
		if why := plan.ProtectReason(*fresh, o); why != "" {
			return why
		}
		if fresh.Kind != scan.KindDir || fresh.Reused || fresh.Evict != planned.Evict {
			return "could not re-measure the idle ages now: " + fresh.StaleReason
		}
		if scan.BytesIdle(fresh.Idle, int(cutoff/time.Hour)) <= 0 {
			return "no unit is idle for " + plan.Age(cutoff) + " any more"
		}
		if !allowedPath(fresh.Path) {
			return "path is not under a clean: true cache entry"
		}
		return ""
	}
	if why := plan.ProtectReason(*fresh, o); why != "" {
		return why
	}
	if fresh.Kind == scan.KindBuildCache && fresh.Shared {
		return "shared build cache: frees nothing alone"
	}
	if fresh.Kind == scan.KindDir && fresh.Reused {
		return "could not re-measure now: " + fresh.StaleReason
	}
	if fresh.LastUsed.After(planned.LastUsed) {
		what := "used"
		if fresh.Kind == scan.KindDir {
			what = "written"
		}
		return fmt.Sprintf("%s since the plan was made", what)
	}
	if fresh.Kind == scan.KindDir && !allowedPath(fresh.Path) {
		return "path is not under a clean: true cache entry"
	}
	if fresh.Kind == scan.KindBuildCache && fresh.Builder != "" {
		return "named buildx builder: prune it with docker buildx by hand"
	}
	return ""
}

// AllowedPath reports whether path is one of the given clean cache paths (or
// matches one as a glob) and is a clean absolute path at least three
// levels deep. Anything else is never removed.
func AllowedPath(patterns []string) func(string) bool {
	return func(p string) bool {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.Count(p, "/") < 3 {
			return false
		}
		for _, pat := range patterns {
			if ok, _ := filepath.Match(pat, p); ok {
				return true
			}
		}
		return false
	}
}

// SkipNamedVolume is the reason a volume outside the allow rules is skipped.
const SkipNamedVolume = "named volume may hold data; list it under apply.volumes to allow"

var (
	reRunnerCacheVolume = regexp.MustCompile(`^runner-.+-project-.+-cache-.+$`)
	reAnonymousVolume   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// VolumeSkip is the pure rule for volumes: "" when apply may remove the named
// volume (a runner cache volume, an anonymous volume, or a match of one of
// extra), otherwise the reason it is skipped. Nothing else is ever data-safe.
func VolumeSkip(name string, extra []*regexp.Regexp) string {
	if reRunnerCacheVolume.MatchString(name) || reAnonymousVolume.MatchString(name) {
		return ""
	}
	for _, re := range extra {
		if re.MatchString(name) {
			return ""
		}
	}
	return SkipNamedVolume
}

// Veto builds the plan's Veto for apply: a directory must sit under a clean
// root, a volume must pass VolumeSkip. Images and build cache are not vetoed
// here (keep rules and Docker's own in-use refusal guard them).
func Veto(allowedPath func(string) bool, volumes []*regexp.Regexp) func(scan.Item) string {
	return func(it scan.Item) string {
		if it.Service != "" {
			return "shared service " + it.Service + ": measure only"
		}
		switch it.Kind {
		case scan.KindDir:
			if !allowedPath(it.Path) {
				return "measure only: not under a clean: true cache entry"
			}
		case scan.KindVolume:
			return VolumeSkip(it.Name, volumes)
		}
		return ""
	}
}

// OverMaxDelete is the skip reason of an action that does not fit under --max-delete.
const OverMaxDelete = "over --max-delete"

// CapReclaim makes max a real maximum: actions are taken in order, and an eligible one bigger than what is
// left of the cap is skipped and reported ("over --max-delete"); a later one that still fits runs. So the
// planned reclaim of the run never exceeds max. max <= 0 means no cap.
func CapReclaim(actions []Action, max int64) []Action {
	if max <= 0 {
		return actions
	}
	out := make([]Action, len(actions))
	copy(out, actions)
	left := max
	for i := range out {
		if out[i].Skip != "" {
			continue
		}
		if out[i].Reclaim > left {
			out[i].Skip = fmt.Sprintf("%s %s: needs %s, %s of the cap left", OverMaxDelete, units.Human(max), units.Human(out[i].Reclaim), units.Human(left))
			continue
		}
		left -= out[i].Reclaim
	}
	return out
}

// Summarize turns results into the team-visible LastApply. It returns false
// when nothing was done or failed, so a run that only skipped never replaces
// the record of the last real cleanup.
func Summarize(res []Result, now time.Time) (scan.LastApply, bool) {
	la := scan.LastApply{Time: now.UTC(), Actions: []string{}}
	var errs, dones []string
	for _, r := range res {
		line := fmt.Sprintf("%s (%s)", r.Action, units.Human(r.Reclaim))
		switch r.Outcome {
		case "done":
			la.Done++
			la.FreedBytes += r.Reclaim
			dones = append(dones, "done: "+line)
		case "error":
			la.Failed++
			errs = append(errs, "failed: "+line+": "+r.Detail)
		case "skipped":
			la.Skipped++
		}
	}
	la.Actions = append(append(la.Actions, errs...), dones...)
	if len(la.Actions) > scan.MaxLastApplyActions {
		la.Actions = la.Actions[:scan.MaxLastApplyActions]
	}
	return la, la.Done+la.Failed > 0
}

type Action struct {
	Item    scan.Item
	Kind    string        // image | volume | dir | buildcache
	Cutoff  time.Duration // dir with Item.Evict: delete units idle at least this long
	Why     string
	Reclaim int64
	Hours   int // buildcache: until filter
	Skip    string
}

func (a Action) Describe() string {
	switch a.Kind {
	case scan.KindImage:
		return "docker rmi " + plan.Quote(a.Item.Ref)
	case scan.KindVolume:
		return "docker volume rm " + plan.Quote(a.Item.Ref)
	case scan.KindDir:
		if a.Cutoff > 0 {
			return fmt.Sprintf("evict %s idle >= %s from %s", a.Item.Evict, plan.Age(a.Cutoff), a.Item.Path)
		}
		return "empty directory " + a.Item.Path
	case scan.KindBuildCache:
		return fmt.Sprintf("docker builder prune --force --filter until=%dh", a.Hours)
	}
	return a.Kind
}

// Build turns picked candidates into actions, re-checking each against fresh.
// Build-cache records collapse into one prune whose filter reaches the newest
// record that is still eligible.
func Build(picked []plan.Candidate, fresh *scan.Snapshot, o plan.Options, allowedPath func(string) bool) []Action {
	byID := map[string]*scan.Item{}
	for i := range fresh.Items {
		byID[fresh.Items[i].ID] = &fresh.Items[i]
	}
	o.Now = fresh.Time
	if o.Veto == nil { // never rely on the caller to remember the data-safety rules
		o.Veto = Veto(allowedPath, nil)
	}
	cutoffs := plan.EvictCutoffs(picked)
	evictIdx := map[string]int{}
	var out []Action
	var bcNewest time.Time
	var bcReclaim int64
	var bcIdx = -1
	for _, c := range picked {
		it := c.Item
		if c.Cutoff > 0 { // one action per evict item, by the youngest picked cutoff
			if i, ok := evictIdx[it.ID]; ok {
				if out[i].Skip == "" {
					out[i].Reclaim += c.Reclaim
				}
				continue
			}
			cut := cutoffs[it.ID]
			a := Action{Item: it, Kind: it.Kind, Cutoff: cut, Why: c.Why, Reclaim: c.Reclaim}
			fresh := byID[it.ID]
			a.Skip = RecheckCutoff(it, fresh, cut, o, allowedPath)
			evictIdx[it.ID] = len(out)
			out = append(out, a)
			continue
		}
		a := Action{Item: it, Kind: it.Kind, Why: c.Why, Reclaim: c.Reclaim}
		a.Skip = Recheck(it, byID[it.ID], o, allowedPath)
		if it.Kind == scan.KindBuildCache {
			if a.Skip != "" {
				out = append(out, a)
				continue
			}
			if bcIdx < 0 {
				out = append(out, Action{Kind: scan.KindBuildCache, Item: scan.Item{Name: "build cache records"}})
				bcIdx = len(out) - 1
			}
			bcReclaim += c.Reclaim
			if it.LastUsed.After(bcNewest) {
				bcNewest = it.LastUsed
			}
			continue
		}
		out = append(out, a)
	}
	if bcIdx >= 0 {
		out[bcIdx].Reclaim = bcReclaim
		out[bcIdx].Hours = plan.PruneHours(bcNewest, o)
	}
	for _, i := range evictIdx { // the plan's byte count is a lower bound; the fresh walk is exact
		if a := &out[i]; a.Skip == "" {
			if f := byID[a.Item.ID]; f != nil {
				a.Reclaim = scan.BytesIdle(f.Idle, int(a.Cutoff/time.Hour))
			}
		}
	}
	return out
}

type Result struct {
	Time    time.Time `json:"time"`
	Action  string    `json:"action"`
	Item    string    `json:"item"`
	Reclaim int64     `json:"reclaim_bytes"`
	Outcome string    `json:"outcome"` // done | error | skipped | dry-run
	Detail  string    `json:"detail,omitempty"`
}

// Run executes the actions. Without confirm nothing is executed: every
// eligible action is reported as dry-run. Every action is logged as one JSON
// line to log.
func Run(ctx context.Context, actions []Action, ex Exec, confirm bool, log io.Writer, now func() time.Time) []Result {
	var res []Result
	emit := func(a Action, outcome, detail string) {
		r := Result{Time: now().UTC(), Action: a.Describe(), Item: a.Item.Name, Reclaim: a.Reclaim, Outcome: outcome, Detail: detail}
		res = append(res, r)
		if log != nil {
			b, _ := json.Marshal(r)
			fmt.Fprintln(log, string(b))
		}
	}
	for _, a := range actions {
		switch {
		case a.Skip != "":
			emit(a, "skipped", a.Skip)
			continue
		case !confirm:
			emit(a, "dry-run", "")
			continue
		}
		if err := ctx.Err(); err != nil {
			emit(a, "error", err.Error())
			continue
		}
		var err error
		switch a.Kind {
		case scan.KindImage:
			refs := a.Item.Tags
			if len(refs) == 0 {
				refs = []string{a.Item.Ref}
			}
			for _, r := range refs {
				if err = ex.RemoveImage(ctx, r); err != nil {
					break
				}
			}
		case scan.KindVolume:
			err = ex.RemoveVolume(ctx, a.Item.Ref)
		case scan.KindDir:
			if a.Cutoff > 0 {
				err = ex.EvictDir(ctx, a.Item.Path, a.Item.Evict, now().Add(-a.Cutoff))
			} else {
				err = ex.RemoveDir(ctx, a.Item.Path)
			}
		case scan.KindBuildCache:
			err = ex.PruneBuildCache(ctx, a.Hours)
		default:
			err = fmt.Errorf("unknown kind %q", a.Kind)
		}
		if err != nil {
			emit(a, "error", err.Error())
		} else {
			emit(a, "done", "")
		}
	}
	return res
}

// LogFile opens the per-run action log in the state dir.
func LogFile(dir string, now time.Time) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, "apply-"+now.UTC().Format("20060102T150405Z")+".log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
}

// Evictions turns the actions that ran ("done") into the record the pool page
// shows: bytes freed per mount and idle bucket. res is in the order of actions.
func Evictions(actions []Action, res []Result, now time.Time) []scan.Eviction {
	var out []scan.Eviction
	for i, a := range actions {
		if i >= len(res) || res[i].Outcome != "done" || a.Item.Mount == "" || a.Reclaim <= 0 {
			continue
		}
		out = append(out, scan.Eviction{Time: now.UTC(), Mount: a.Item.Mount, Hours: int(a.Cutoff / time.Hour), Bytes: a.Reclaim,
			Name: a.Item.Name, Path: a.Item.Path, Owner: a.Item.Owner, ProjectID: scan.ProjectID(a.Item), Shared: a.Item.Kind == scan.KindDir && scan.ProjectID(a.Item) == ""})
	}
	return out
}
