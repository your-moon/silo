package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/apply"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/lock"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/prewarm"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/topo"
	"github.com/your-moon/silo/internal/units"
)

// applyOpts are the flags of `silo apply`.
type applyOpts struct {
	target    float64
	budgets   bool
	recent    time.Duration
	unknown   bool
	maxDelete int64
	yes       bool
}

// imageSource is the Docker API as pre-warming uses it.
type imageSource interface {
	Present(ctx context.Context, ref string) (bool, error)
	Pull(ctx context.Context, ref string) error
}

// applyEnv is everything runApply touches outside its own logic, so a test can run every path of the command
// without Docker, a real disk or a real clock.
type applyEnv struct {
	cfg          *config.Config
	store        state.Store
	growth       map[string]topo.GrowthInfo
	pressure     func() (float64, bool)
	refreshDisks func([]scan.Disk) ([]scan.Disk, []string)
	rescan       func(ctx context.Context, dirs map[string]bool, history []*scan.Snapshot) (*scan.Snapshot, error)
	exec         apply.Exec
	images       imageSource // CI base images: is one present, pull one (nil: pre-warming is off)
	badRoots     []string
	out, errw    io.Writer
	now          func() time.Time
}

func cmdApply(args []string) error {
	var c common
	fs := flag.NewFlagSet("apply", flag.ExitOnError)
	c.flags(fs)
	from := fs.String("plan-from", "latest", "which plan to act on: latest (a plan built from the newest scan)")
	target := fs.Float64("target-used", 0, "optional hard cap: also act when a disk is above this used% (default off; the headroom rule is the normal trigger)")
	budgets := fs.Bool("budgets", false, "also act on the own items of owners over a budget marked enforce: true")
	recent := fs.Duration("protect-recent", 2*time.Hour, "never remove items written/used within this time")
	unknown := fs.Bool("include-unknown", false, "allow items whose owner is unknown")
	maxDelete := fs.String("max-delete", "50GiB", `a real maximum on the planned reclaim of one run: an item bigger than what is left of it is skipped and reported "over --max-delete"`)
	printRoots := fs.Bool("print-roots", false, "print the directories apply may write (the parents of clean: true entries) and exit")
	yes := fs.Bool("yes", false, "actually delete; without it this is a dry run")
	var ag agentFlags
	ag.flags(fs)
	fs.Parse(args)
	if *yes && runtime.GOOS != "linux" {
		return fmt.Errorf("apply --yes deletes only on Linux (it checks mounts in /proc/self/mountinfo); a dry run works everywhere")
	}
	if *from != "latest" {
		return fmt.Errorf("--plan-from supports only \"latest\"")
	}
	if *target < 0 || *target >= 100 {
		return fmt.Errorf("--target-used must be 0 (off) or between 0 and 100")
	}
	maxBytes, err := units.Parse(*maxDelete)
	if err != nil || maxBytes <= 0 {
		return fmt.Errorf("--max-delete: bad size %q", *maxDelete)
	}
	cfg, store, cres, err := c.loadAgent(ag, !*printRoots) // print-roots runs as root from install.sh: it must not leave a root-owned last-good copy
	if err != nil {
		return err
	}
	if *printRoots {
		for _, r := range cfg.CleanRoots() {
			fmt.Println(r)
		}
		return nil
	}
	env := applyEnv{cfg: cfg, store: store, growth: cres.GuestGrowth(), pressure: cres.PressureFunc(scan.IOPressure),
		refreshDisks: scan.RefreshDisks, exec: apply.Real{API: scan.NewAPIClient(scan.SocketPath(), 5*time.Minute)},
		images:   prewarm.Docker{API: scan.NewAPIClient(scan.SocketPath(), 15*time.Minute)},
		badRoots: apply.ReadOnlyCleanRoots(cfg.CleanRoots()), out: os.Stdout, errw: os.Stderr, now: time.Now}
	env.rescan = func(ctx context.Context, dirs map[string]bool, history []*scan.Snapshot) (*scan.Snapshot, error) {
		return scan.Run(ctx, scan.Options{Config: cfg, History: history, OnlyDirs: dirs, Pressure: env.pressure})
	}
	if *yes && cfg.EffectiveMode() == config.ModeAuto {
		sweepDB(cfg)      // expired database leases and idle templates, before the disk plan
		seedGradleRO(cfg) // the read-only Gradle dependency cache, at most daily and only when a home changed
	}
	return runApply(applyOpts{target: *target, budgets: *budgets, recent: *recent, unknown: *unknown, maxDelete: maxBytes, yes: *yes}, env)
}

// runApply is one run of `silo apply`. Every way out of it, the fast path included, leaves last-check.json
// behind when it was started with --yes (the 5-minute timer), so the page can say when the host was last
// looked at and what came of it, not only when something was deleted.
func runApply(o applyOpts, e applyEnv) (err error) {
	var chk *scan.LastCheck
	var service []string // mounts that hold only shared services: not apply's to keep above a reserve
	record := func(result, detail string, disks []scan.Disk, hs map[string]plan.Headroom) {
		disks = slices.DeleteFunc(slices.Clone(disks), func(d scan.Disk) bool { return slices.Contains(service, d.Mount) })
		chk = &scan.LastCheck{Time: e.now().UTC(), Result: result, Detail: detail,
			Disks: scan.CheckDisks(disks, func(d scan.Disk) int64 { return hs[d.Mount].Keep })}
	}
	var lastDisks []scan.Disk
	var lastHS map[string]plan.Headroom
	defer func() {
		if err != nil && chk == nil {
			record(scan.CheckError, err.Error(), lastDisks, lastHS)
		}
		if chk != nil && o.yes {
			if werr := scan.WriteLastCheck(e.store.Dir, *chk); werr != nil {
				fmt.Fprintln(e.errw, "silo: writing", scan.LastCheckFile+":", werr)
			}
		}
	}()
	cfg, store, out := e.cfg, e.store, e.out
	dec := apply.Decide(cfg.EffectiveMode(), o.yes)
	if dec.Paused {
		fmt.Fprintln(out, dec.Message)
		record(scan.CheckPaused, dec.Message, nil, nil)
		return nil
	}
	observe := cfg.EffectiveMode() == config.ModeObserve
	if dec.Message != "" {
		fmt.Fprintln(out, dec.Message)
	}
	// The unit's sandbox is the last safety net: a clean root it cannot write is reported on the page
	// (through sandbox.json and the next scan) and never acted on. Only the timer (--yes) records it:
	// an operator's dry run is outside the sandbox and must not clear the unit's record.
	badRoots := e.badRoots
	var problems []string
	for _, r := range badRoots {
		problems = append(problems, apply.SandboxProblem(r))
		fmt.Fprintln(e.errw, "silo:", apply.SandboxProblem(r))
	}
	if o.yes {
		if err := scan.WriteSandbox(store.Dir, problems, e.now()); err != nil {
			fmt.Fprintln(e.errw, "silo: writing", scan.SandboxFile+":", err)
		}
	}
	growth := e.growth // what the guests this host backs may still grow, from the pool server
	// Fast path, no lock, no walk, no docker: statfs now plus the newest snapshot (it holds each
	// disk's burst). When every disk keeps its headroom there is nothing to do.
	if first, err := store.ReadNewest(); err == nil {
		disks, _ := e.refreshDisks(first.Disks)
		service = plan.ServiceOnlyMounts(first)
		lastDisks, lastHS = disks, plan.HeadroomsWith(cfg, disks, growth)
		if line, need := headroomLine(cfg, disks, o.target, growth, service...); !need {
			fmt.Fprintln(out, line)
			record(scan.CheckOK, serviceShort(disks, lastHS, o.target, service), disks, lastHS)
			prewarmStep(o, e, disks, lastHS, service)
			return nil
		}
	}
	lk, err := lock.Acquire(store.Dir, lock.DefaultWait, time.Second)
	if errors.Is(err, lock.ErrBusy) {
		fmt.Fprintln(out, "another silo scan or apply still holds the lock after 2 minutes; nothing done")
		return nil // the run that holds it records its own check
	}
	if err != nil {
		return err
	}
	defer lk.Release()
	snap, history, err := store.Latest()
	if err != nil {
		return err
	}
	snap.Disks, _ = e.refreshDisks(snap.Disks) // free space as of now, not as of the scan
	service = plan.ServiceOnlyMounts(snap)
	hs := plan.HeadroomsWith(cfg, snap.Disks, growth)
	lastDisks, lastHS = snap.Disks, hs
	line, need := headroomLine(cfg, snap.Disks, o.target, growth, service...)
	fmt.Fprintln(out, line)
	if !need {
		record(scan.CheckOK, serviceShort(snap.Disks, hs, o.target, service), snap.Disks, hs)
		prewarmStep(o, e, snap.Disks, hs, service)
		return nil
	}
	pol := apply.NewPolicy(cfg, badRoots)
	allowed := pol.Allowed
	opts := pol.Options(plan.Options{Headrooms: hs, TargetPct: o.target, ProtectRecent: o.recent, IncludeUnknown: o.unknown, Now: snap.Time})
	if o.budgets {
		opts.Budgets = cfg.Budgets
	}
	p := plan.Build(snap, opts)
	var picked []plan.Candidate
	for _, d := range p.Disks {
		picked = append(picked, d.Picked...)
	}
	for _, b := range p.Budgets {
		picked = append(picked, b.Picked...)
	}
	printPolicySkips(out, p)
	if len(picked) == 0 {
		fmt.Fprintln(out, "the plan picks nothing; nothing to do")
		record(scan.CheckBelow, "a disk is below its reserve and the plan picks nothing apply may evict", snap.Disks, hs)
		return nil
	}
	for _, cand := range picked {
		fmt.Fprintf(out, "pick     %s: %s\n", cand.Item.Name, cand.Why)
	}
	// Re-measure only the picked directories; Docker data is re-read through the API.
	dirs := map[string]bool{}
	for _, cand := range picked {
		if cand.Item.Kind == scan.KindDir {
			dirs[cand.Item.Path] = true
		}
	}
	fmt.Fprintf(out, "re-checking %d picked directories and Docker before acting (plan from %s)\n", len(dirs), snap.Time.Local().Format("2006-01-02 15:04"))
	fresh, err := e.rescan(context.Background(), dirs, history)
	if err != nil {
		return err
	}
	if line, need := headroomLine(cfg, fresh.Disks, o.target, growth, service...); !need {
		fmt.Fprintln(out, "after the re-check:", line)
		record(scan.CheckOK, "above its reserve again at the re-check", fresh.Disks, plan.HeadroomsWith(cfg, fresh.Disks, growth))
		return nil
	}
	opts.Now = fresh.Time
	actions := apply.MarkSandbox(apply.CapReclaim(apply.Build(picked, fresh, opts, allowed), o.maxDelete), badRoots)
	var logw *os.File
	if dec.Confirm {
		if logw, err = apply.LogFile(store.Dir, e.now()); err != nil {
			return fmt.Errorf("cannot open the action log, not acting: %w", err)
		}
		defer logw.Close()
		fmt.Fprintln(out, "ACTING: every action is logged to", logw.Name())
	} else if observe {
		fmt.Fprintln(out, "observe mode: nothing is changed")
	} else {
		fmt.Fprintln(out, "dry run (nothing is changed); add --yes to act")
	}
	ex := apply.GuardExec{Inner: e.exec, Observe: !dec.Confirm}
	lw := io.Discard
	if logw != nil {
		lw = logw
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	res := apply.Run(ctx, actions, ex, dec.Confirm, lw, e.now)
	var skipped, failed, would int
	for _, r := range res {
		label := r.Outcome
		if observe && r.Outcome == "dry-run" {
			label = "would evict"
		}
		fmt.Fprintf(out, "%-8s %s %s\n", label, r.Action, r.Detail)
		switch r.Outcome {
		case "dry-run":
			would++
		case "skipped":
			skipped++
		case "error":
			failed++
		}
	}
	if !dec.Confirm {
		fmt.Fprintf(out, "%s: %d actions would run, %d skipped by the re-check\n", map[bool]string{true: "observe", false: "dry run"}[observe], would, skipped)
		if observe {
			record(scan.CheckObserve, fmt.Sprintf("would evict %d, %d skipped by the re-check", would, skipped), fresh.Disks, plan.HeadroomsWith(cfg, fresh.Disks, growth))
		}
		return nil
	}
	if err := scan.AppendEvictions(store.Dir, e.now(), apply.Evictions(actions, res, e.now())); err != nil {
		fmt.Fprintln(e.errw, "silo: writing", scan.EvictionsFile+":", err)
	}
	la, rec := apply.Summarize(res, e.now())
	fmt.Fprintf(out, "%d done, %d skipped, %d failed, about %s freed (planned sizes)\n", la.Done, la.Skipped, la.Failed, units.Human(la.FreedBytes))
	if rec {
		if err := scan.WriteLastApply(store.Dir, la); err != nil {
			fmt.Fprintln(e.errw, "silo: writing", scan.LastApplyFile+":", err)
		}
	}
	detail := fmt.Sprintf("%d done, %d skipped, %d failed, about %s freed", la.Done, la.Skipped, la.Failed, units.Human(la.FreedBytes))
	fhs := plan.HeadroomsWith(cfg, fresh.Disks, growth)
	if failed > 0 {
		record(scan.CheckError, detail, fresh.Disks, fhs)
		return fmt.Errorf("%d actions failed", failed)
	}
	// Check whether any disk stayed below its reserve after the run: either the plan already knew it could not
	// reach the reserve, or caps (--max-delete), sandbox blocks, or re-check skips left it short. That is the
	// state a person has to act on (an unmanaged cache, a missing clean: true), so it is "below", not "evicted".
	freedByMount := map[string]int64{}
	for i, r := range res {
		if r.Outcome == "done" && i < len(actions) {
			freedByMount[actions[i].Item.Mount] += actions[i].Item.Size
		}
	}
	freshDisk := map[string]scan.Disk{}
	for _, d := range fresh.Disks {
		freshDisk[d.Mount] = d
	}
	var short []string
	for _, d := range p.Disks {
		if d.Need <= 0 || d.ServiceOnly {
			continue
		}
		if !d.Reachable {
			short = append(short, fmt.Sprintf("%s still %s short of its reserve", d.Disk.Mount, units.Human(d.Gap)))
			continue
		}
		fd, ok := freshDisk[d.Disk.Mount]
		if !ok {
			fd = d.Disk
		}
		keep := fhs[d.Disk.Mount].Keep
		if estFree := fd.Free + freedByMount[d.Disk.Mount]; estFree < keep {
			short = append(short, fmt.Sprintf("%s still %s short of its reserve", d.Disk.Mount, units.Human(keep-estFree)))
		}
	}
	if len(short) > 0 {
		fmt.Fprintln(out, "BELOW after cleanup:", strings.Join(short, "; "), "- nothing else here may be evicted")
		record(scan.CheckBelow, detail+"; "+strings.Join(short, "; "), fresh.Disks, fhs)
		return nil
	}
	record(scan.CheckEvicted, detail, fresh.Disks, fhs)
	return nil
}

// prewarmStep pulls at most one missing base image when the host is idle (every disk but the service-only ones
// above its headroom plus the margin, I/O pressure low). It runs only at the end of a cycle that found nothing to
// evict. In observe mode or a dry run it says what it would pull. A pull never fails the cycle: it is logged and
// recorded.
func prewarmStep(o applyOpts, e applyEnv, disks []scan.Disk, hs map[string]plan.Headroom, service []string) {
	if e.images == nil || len(e.cfg.Prewarm.Images) == 0 {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d := prewarm.Next(prewarm.Input{Cfg: e.cfg, Disks: disks, Headrooms: hs, ServiceOnly: service, Pressure: e.pressure,
		Present: func(ref string) (bool, error) { return e.images.Present(ctx, ref) }})
	if d.Image == "" {
		fmt.Fprintln(e.out, d.Why)
		return
	}
	live := o.yes && e.cfg.EffectiveMode() == config.ModeAuto
	rec := scan.PrewarmEntry{Time: e.now().UTC(), Image: d.Image}
	if !live {
		rec.Outcome = scan.PrewarmWouldPull
		fmt.Fprintf(e.out, "prewarm: would pull %s (not acting: observe mode or dry run)\n", d.Image)
	} else {
		start := e.now()
		err := e.images.Pull(ctx, d.Image)
		rec.Seconds = e.now().Sub(start).Seconds()
		if err != nil {
			rec.Outcome, rec.Detail = scan.PrewarmFailed, err.Error()
			fmt.Fprintf(e.errw, "silo: prewarm: pulling %s failed: %v\n", d.Image, err)
		} else {
			rec.Outcome = scan.PrewarmPulled
			fmt.Fprintf(e.out, "prewarm: pulled %s in %.0f s\n", d.Image, rec.Seconds)
		}
	}
	if o.yes {
		if err := scan.AppendPrewarm(e.store.Dir, e.now(), rec); err != nil {
			fmt.Fprintln(e.errw, "silo: writing", scan.PrewarmFile+":", err)
		}
	}
}

// headroomLine is the one log line of a run: each disk's free space against
// the headroom it keeps. need is true when any disk is below it (or above the cap), except the service-only
// mounts: those are left to the service's own cleanup.
func headroomLine(cfg *config.Config, disks []scan.Disk, capPct float64, growth map[string]topo.GrowthInfo, serviceOnly ...string) (line string, need bool) {
	var parts []string
	hs := plan.HeadroomsWith(cfg, disks, growth)
	for _, d := range disks {
		h := hs[d.Mount]
		state := "ok"
		if plan.NeedBytes(d, &h, capPct) > 0 {
			if slices.Contains(serviceOnly, d.Mount) {
				state = "below, left to the service that owns it"
			} else {
				state, need = "BELOW", true
			}
		}
		why := fmt.Sprintf("burst %s", units.Human(h.Burst))
		if h.Guest > 0 {
			why = fmt.Sprintf("own %s + %s", units.Human(h.Own), h.GuestNote)
		}
		parts = append(parts, fmt.Sprintf("%s free %s, keeps >= %s (%s) %s", d.Mount, units.Human(d.Free), units.Human(h.Keep), why, state))
	}
	if len(parts) == 0 {
		return "no disks known; nothing to do", false
	}
	if need {
		return strings.Join(parts, "; "), true
	}
	return strings.Join(parts, "; ") + "; nothing to do", false
}

// serviceShort is the note a good check keeps about the service-only mounts that are below their reserve.
func serviceShort(disks []scan.Disk, hs map[string]plan.Headroom, capPct float64, service []string) string {
	var out []string
	for _, d := range disks {
		h := hs[d.Mount]
		if slices.Contains(service, d.Mount) && plan.NeedBytes(d, &h, capPct) > 0 {
			out = append(out, fmt.Sprintf("%s has %s free and holds only a shared service: left to its own cleanup", d.Mount, units.Human(d.Free)))
		}
	}
	return strings.Join(out, "; ")
}

// printPolicySkips lists what the plan would have picked but apply may never
// touch: measure-only directories and named volumes that may hold data.
func printPolicySkips(w io.Writer, p plan.Plan) {
	var n int
	var total int64
	var top []plan.Excluded
	for _, d := range p.Disks {
		for _, e := range d.Protected {
			if e.Reason == apply.SkipNamedVolume || strings.HasPrefix(e.Reason, "measure only") {
				n++
				total += e.Item.Size
				top = append(top, e)
			}
		}
	}
	if n == 0 {
		return
	}
	sort.Slice(top, func(i, j int) bool { return top[i].Item.Size > top[j].Item.Size })
	fmt.Fprintf(w, "never touched by apply: %d items, %s\n", n, units.Human(total))
	for i, e := range top {
		if i == 5 {
			break
		}
		fmt.Fprintf(w, "  skipped  %s %s: %s\n", e.Item.Kind, e.Item.Name, e.Reason)
	}
}
