package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/apply"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

var applyAt = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// fakeExec records what apply would have deleted.
type fakeExec struct {
	apply.Exec
	dirs []string
	err  error
}

func (f *fakeExec) RemoveDir(_ context.Context, p string) error {
	f.dirs = append(f.dirs, p)
	return f.err
}

// applyRig is one host: a state dir holding a scan, a config, one 20 GiB directory idle for 10 days and a
// disk whose free space the test chooses.
type applyRig struct {
	t     *testing.T
	env   applyEnv
	exec  *fakeExec
	free  int64
	items []scan.Item
}

func newRig(t *testing.T, mode string, free int64, tweak ...func(*applyRig)) *applyRig {
	t.Helper()
	cacheRoot := filepath.Join(t.TempDir(), "caches")
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
mode: %s
caches:
  - {name: c, path: "%s/*", kind: job-cache, clean: true, owner: o}
disks:
  - {mount: /mnt/x, min_free: 10GiB}
`, mode, cacheRoot)), true)
	if err != nil {
		t.Fatal(err)
	}
	r := &applyRig{t: t, free: free, exec: &fakeExec{}}
	path := filepath.Join(cacheRoot, "job")
	r.items = []scan.Item{{ID: "dir:" + path, Name: "c/job", Kind: scan.KindDir, Sub: "job-cache", Owner: "o", Path: path,
		Size: 20 << 30, LastUsed: applyAt.Add(-10 * 24 * time.Hour), Mount: "/mnt/x", MeasuredAt: applyAt.Add(-time.Minute)}}
	for _, f := range tweak {
		f(r)
	}
	store := state.Store{Dir: t.TempDir()}
	if err := store.Save(r.snapshot()); err != nil {
		t.Fatal(err)
	}
	r.env = applyEnv{cfg: cfg, store: store, now: func() time.Time { return applyAt.Add(time.Minute) },
		out: &bytes.Buffer{}, errw: &bytes.Buffer{}, exec: r.exec,
		refreshDisks: func(d []scan.Disk) ([]scan.Disk, []string) {
			out := append([]scan.Disk(nil), d...)
			for i := range out {
				out[i].Free = r.free
			}
			return out, nil
		},
		rescan: func(context.Context, map[string]bool, []*scan.Snapshot) (*scan.Snapshot, error) {
			return r.snapshot(), nil
		}}
	return r
}

func (r *applyRig) snapshot() *scan.Snapshot {
	return &scan.Snapshot{SchemaVersion: 1, Time: applyAt, Host: "h",
		Disks: []scan.Disk{{Mount: "/mnt/x", Size: 100 << 30, Used: 100<<30 - r.free, Free: r.free}}, Items: r.items}
}

func (r *applyRig) check() *scan.LastCheck {
	r.t.Helper()
	lc := scan.ReadLastCheck(r.env.store.Dir)
	if lc == nil {
		r.t.Fatal("no last-check.json written")
	}
	return lc
}

const gibBytes = int64(1) << 30

// Every way out of `silo apply --yes` writes last-check.json with the result that happened.
func TestApplyWritesLastCheckOnEveryPath(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}

	t.Run("fast path: every disk above its reserve", func(t *testing.T) {
		r := newRig(t, "auto", 50*gibBytes)
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		lc := r.check()
		if lc.Result != scan.CheckOK || len(lc.Disks) != 1 || lc.Disks[0].Free != 50*gibBytes || lc.Disks[0].Keep != 10*gibBytes || !lc.Time.Equal(applyAt.Add(time.Minute)) {
			t.Fatalf("%+v", lc)
		}
		if len(r.exec.dirs) != 0 {
			t.Fatal("deleted on the fast path")
		}
	})
	t.Run("evicted", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes)
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		lc := r.check()
		if lc.Result != scan.CheckEvicted || !strings.Contains(lc.Detail, "1 done") || len(r.exec.dirs) != 1 {
			t.Fatalf("%+v dirs %v\n%s", lc, r.exec.dirs, r.env.out)
		}
	})
	t.Run("observe: planned, nothing deleted", func(t *testing.T) {
		r := newRig(t, "observe", 5*gibBytes)
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		lc := r.check()
		if lc.Result != scan.CheckObserve || !strings.Contains(lc.Detail, "would evict 1") || len(r.exec.dirs) != 0 {
			t.Fatalf("%+v dirs %v", lc, r.exec.dirs)
		}
	})
	t.Run("paused", func(t *testing.T) {
		r := newRig(t, "paused", 5*gibBytes)
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		if lc := r.check(); lc.Result != scan.CheckPaused || len(r.exec.dirs) != 0 {
			t.Fatalf("%+v", lc)
		}
	})
	t.Run("error: a deletion failed", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes)
		r.exec.err = errors.New("device busy")
		if err := runApply(yes, r.env); err == nil {
			t.Fatal("a failed action must be an error")
		}
		if lc := r.check(); lc.Result != scan.CheckError || !strings.Contains(lc.Detail, "1 failed") {
			t.Fatalf("%+v", lc)
		}
	})
	t.Run("error: the re-check scan failed", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes)
		r.env.rescan = func(context.Context, map[string]bool, []*scan.Snapshot) (*scan.Snapshot, error) {
			return nil, errors.New("docker api: refused")
		}
		if err := runApply(yes, r.env); err == nil {
			t.Fatal("want the error")
		}
		if lc := r.check(); lc.Result != scan.CheckError || lc.Detail != "docker api: refused" || len(lc.Disks) != 1 {
			t.Fatalf("%+v", lc)
		}
	})
	t.Run("below its reserve and nothing apply may evict", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes, func(r *applyRig) { r.items = nil })
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		if lc := r.check(); lc.Result != scan.CheckBelow {
			t.Fatalf("%+v", lc)
		}
	})
	t.Run("evicted everything it may and still below its reserve", func(t *testing.T) {
		// 5 GiB free, 10 GiB kept, 1 GiB evictable: the run acts, and the disk is still short, which is the
		// state a person has to see (otherwise every run reads "evicted" while a cache with no clean: true fills /).
		r := newRig(t, "auto", 5*gibBytes, func(r *applyRig) { r.items[0].Size = 1 << 30 })
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		lc := r.check()
		if lc.Result != scan.CheckBelow || !strings.Contains(lc.Detail, "1 done") || !strings.Contains(lc.Detail, "short") || len(r.exec.dirs) != 1 {
			t.Fatalf("%+v dirs %v\n%s", lc, r.exec.dirs, r.env.out)
		}
	})
	t.Run("above its reserve again at the re-check", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes)
		r.env.rescan = func(context.Context, map[string]bool, []*scan.Snapshot) (*scan.Snapshot, error) {
			s := r.snapshot()
			s.Disks[0].Free = 60 * gibBytes
			return s, nil
		}
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		if lc := r.check(); lc.Result != scan.CheckOK || len(r.exec.dirs) != 0 {
			t.Fatalf("%+v", lc)
		}
	})
	t.Run("a dry run (no --yes) leaves no record", func(t *testing.T) {
		r := newRig(t, "auto", 5*gibBytes)
		if err := runApply(applyOpts{recent: 2 * time.Hour, maxDelete: 50 * gibBytes}, r.env); err != nil {
			t.Fatal(err)
		}
		if scan.ReadLastCheck(r.env.store.Dir) != nil || len(r.exec.dirs) != 0 {
			t.Fatal("an operator's dry run must not claim a check or delete")
		}
	})
}

// The cap is a maximum on the planned reclaim of the run: the 20 GiB item does not fit under 10 GiB.
// Because nothing was freed and the disk is still below its reserve, last-check records "below", not "evicted".
func TestApplySkipsAnItemOverMaxDelete(t *testing.T) {
	r := newRig(t, "auto", 5*gibBytes)
	if err := runApply(applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 10 * gibBytes}, r.env); err != nil {
		t.Fatal(err)
	}
	if len(r.exec.dirs) != 0 || !strings.Contains(r.env.out.(*bytes.Buffer).String(), "over --max-delete") {
		t.Fatalf("dirs %v\n%s", r.exec.dirs, r.env.out)
	}
	if lc := r.check(); lc.Result != scan.CheckBelow || !strings.Contains(lc.Detail, "short") {
		t.Fatalf("capped run still below reserve must record below: %+v", lc)
	}
}

// addServiceMount gives the rig a 40 GiB mount below its reserve, with only a shared service on it (or, with
// other, an ordinary cache next to the service).
func addServiceMount(r *applyRig, other bool) {
	add := func(s *scan.Snapshot) *scan.Snapshot {
		s.Disks = append(s.Disks, scan.Disk{Mount: "/var/kvm/buildkit", Size: 40 << 30, Used: 29 << 30, Free: 11 << 30})
		s.Items = append(append([]scan.Item(nil), s.Items...), scan.Item{ID: "dir:/var/kvm/buildkit/data", Name: "buildkit", Kind: scan.KindDir, Service: "buildkit", Owner: config.ServiceOwner,
			Path: "/var/kvm/buildkit/data", Size: 28 << 30, LastUsed: applyAt.Add(-time.Hour), Mount: "/var/kvm/buildkit"})
		if other {
			s.Items = append(s.Items, scan.Item{ID: "dir:/var/kvm/buildkit/x", Name: "x", Kind: scan.KindDir, Owner: "o", Path: "/var/kvm/buildkit/x", Size: 1 << 30,
				LastUsed: applyAt.Add(-time.Hour), Mount: "/var/kvm/buildkit"})
		}
		return s
	}
	r.env.cfg.Disks = append(r.env.cfg.Disks, config.Disk{Mount: "/var/kvm/buildkit", MinFree: "13GiB", Bytes: 13 << 30})
	r.env.refreshDisks = func(d []scan.Disk) ([]scan.Disk, []string) {
		out := append([]scan.Disk(nil), d...)
		for i := range out {
			if out[i].Mount == "/mnt/x" {
				out[i].Free = r.free
			}
		}
		return out, nil
	}
	r.env.rescan = func(context.Context, map[string]bool, []*scan.Snapshot) (*scan.Snapshot, error) {
		return add(r.snapshot()), nil
	}
	if err := r.env.store.Save(add(r.snapshot())); err != nil {
		r.t.Fatal(err)
	}
}

func TestApplyLeavesAServiceOnlyMountToItsService(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}
	for _, c := range []struct {
		name  string
		free  int64 // of the ordinary disk, which keeps 10 GiB
		other bool
		size  int64 // of the evictable directory there
		want  string
		note  string
	}{
		{"nothing else is short", 50 * gibBytes, false, 20 << 30, scan.CheckOK, "/var/kvm/buildkit has 11.0 GiB free and holds only a shared service"},
		{"the ordinary disk is short and is cleaned", 5 * gibBytes, false, 20 << 30, scan.CheckEvicted, "1 done"},
		{"the ordinary disk stays short", 5 * gibBytes, false, 1 << 30, scan.CheckBelow, "/mnt/x still"},
		{"a mount with an ordinary cache next to the service", 50 * gibBytes, true, 20 << 30, scan.CheckBelow, "nothing apply may evict"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "auto", c.free, func(r *applyRig) { r.items[0].Size = c.size })
			addServiceMount(r, c.other)
			if err := runApply(yes, r.env); err != nil {
				t.Fatal(err)
			}
			lc := r.check()
			if lc.Result != c.want || !strings.Contains(lc.Detail, c.note) {
				t.Fatalf("%+v\n%s", lc, r.env.out)
			}
			if c.want != scan.CheckOK && !c.other && strings.Contains(lc.Detail, "buildkit") {
				t.Errorf("the service's mount is not apply's shortfall: %s", lc.Detail)
			}
			if !c.other && len(lc.Disks) != 1 { // the page reads them out as "all disks above reserve (...)"
				t.Errorf("disks %+v", lc.Disks)
			}
		})
	}
}
