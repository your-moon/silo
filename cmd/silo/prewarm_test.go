package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

type fakeImages struct {
	have   map[string]bool
	pulled []string
	err    error
}

func (f *fakeImages) Present(_ context.Context, ref string) (bool, error) { return f.have[ref], nil }
func (f *fakeImages) Pull(_ context.Context, ref string) error {
	f.pulled = append(f.pulled, ref)
	if f.err == nil {
		f.have[ref] = true
	}
	return f.err
}

func prewarmRig(t *testing.T, mode string, free int64, imgs *fakeImages) *applyRig {
	r := newRig(t, mode, free)
	r.env.cfg.Prewarm.Images = []string{"golang:1.24", "node:22"}
	r.env.images = imgs
	r.env.pressure = func() (float64, bool) { return 1, true }
	return r
}

func TestApplyPrewarmsOneImagePerCycleAndRecordsIt(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}
	imgs := &fakeImages{have: map[string]bool{}}
	r := prewarmRig(t, "auto", 80*gibBytes, imgs)
	if err := runApply(yes, r.env); err != nil {
		t.Fatal(err)
	}
	if len(imgs.pulled) != 1 || imgs.pulled[0] != "golang:1.24" {
		t.Fatalf("pulled %v: one image per cycle, in order\n%s", imgs.pulled, r.env.out)
	}
	if err := runApply(yes, r.env); err != nil || len(imgs.pulled) != 2 || imgs.pulled[1] != "node:22" {
		t.Fatalf("second cycle: %v %v", imgs.pulled, err)
	}
	runApply(yes, r.env) // all present now
	if len(imgs.pulled) != 2 {
		t.Fatalf("pulled again: %v", imgs.pulled)
	}
	rec := scan.ReadPrewarm(r.env.store.Dir, applyAt.Add(time.Hour))
	if len(rec) != 2 || rec[0].Outcome != scan.PrewarmPulled || rec[0].Image != "golang:1.24" {
		t.Fatalf("record %+v", rec)
	}
}

func TestApplyNeverPrewarmsBelowHeadroomOrInObserveOrDryRun(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}
	// free 5 GiB is below the 10 GiB reserve: the cycle evicts, and pulls nothing.
	imgs := &fakeImages{have: map[string]bool{}}
	r := prewarmRig(t, "auto", 5*gibBytes, imgs)
	runApply(yes, r.env)
	if len(imgs.pulled) != 0 {
		t.Fatalf("pulled %v on a disk below its reserve", imgs.pulled)
	}
	// 12 GiB free is above the reserve but inside the margin (10 + max(5, 10/4) = 15 GiB): no pull.
	imgs = &fakeImages{have: map[string]bool{}}
	r = prewarmRig(t, "auto", 12*gibBytes, imgs)
	runApply(yes, r.env)
	if len(imgs.pulled) != 0 || !strings.Contains(r.env.out.(interface{ String() string }).String(), "waits for") {
		t.Fatalf("pulled %v inside the margin\n%s", imgs.pulled, r.env.out)
	}
	// Observe mode only says what it would pull.
	imgs = &fakeImages{have: map[string]bool{}}
	r = prewarmRig(t, "observe", 80*gibBytes, imgs)
	runApply(yes, r.env)
	if len(imgs.pulled) != 0 {
		t.Fatalf("observe pulled %v", imgs.pulled)
	}
	if rec := scan.ReadPrewarm(r.env.store.Dir, applyAt.Add(time.Hour)); len(rec) != 1 || rec[0].Outcome != scan.PrewarmWouldPull {
		t.Fatalf("observe record %+v", rec)
	}
	// A dry run (no --yes) pulls nothing and writes nothing.
	imgs = &fakeImages{have: map[string]bool{}}
	r = prewarmRig(t, "auto", 80*gibBytes, imgs)
	runApply(applyOpts{recent: 2 * time.Hour, maxDelete: 50 * gibBytes}, r.env)
	if len(imgs.pulled) != 0 || len(scan.ReadPrewarm(r.env.store.Dir, applyAt.Add(time.Hour))) != 0 {
		t.Fatalf("dry run pulled %v", imgs.pulled)
	}
}

func TestApplyPrewarmFailureIsRecordedAndDoesNotFailTheCycle(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}
	imgs := &fakeImages{have: map[string]bool{}, err: errors.New("pull access denied")}
	r := prewarmRig(t, "auto", 80*gibBytes, imgs)
	if err := runApply(yes, r.env); err != nil {
		t.Fatalf("a failed pull failed the cycle: %v", err)
	}
	rec := scan.ReadPrewarm(r.env.store.Dir, applyAt.Add(time.Hour))
	if len(rec) != 1 || rec[0].Outcome != scan.PrewarmFailed || !strings.Contains(rec[0].Detail, "denied") {
		t.Fatalf("%+v", rec)
	}
	if lc := r.check(); lc.Result != scan.CheckOK {
		t.Fatalf("check %+v", lc)
	}
}

func TestApplyPrewarmsPastAFullServiceOnlyMount(t *testing.T) {
	yes := applyOpts{yes: true, recent: 2 * time.Hour, maxDelete: 50 * gibBytes}
	for _, c := range []struct {
		name  string
		free  int64
		other bool
		want  int
	}{
		{"only a service on the full mount", 80 * gibBytes, false, 1},
		{"an ordinary cache there too", 80 * gibBytes, true, 0},
		{"the ordinary disk inside its margin", 12 * gibBytes, false, 0},
	} {
		imgs := &fakeImages{have: map[string]bool{}}
		r := prewarmRig(t, "auto", c.free, imgs)
		addServiceMount(r, c.other)
		if err := runApply(yes, r.env); err != nil {
			t.Fatal(err)
		}
		if len(imgs.pulled) != c.want {
			t.Errorf("%s: pulled %v\n%s", c.name, imgs.pulled, r.env.out)
		}
	}
}
