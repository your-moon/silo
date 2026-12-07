package apply

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func opts() plan.Options {
	return plan.Options{ProtectRecent: 2 * time.Hour, Now: now, Keep: nodeKeeper{}}
}

type nodeKeeper struct{}

func (nodeKeeper) Keeps(kind, name string) bool {
	return kind == "image" && strings.HasPrefix(name, "node:")
}

func vol(id string, ageH int) scan.Item {
	return scan.Item{ID: id, Name: id, Ref: id, Kind: scan.KindVolume, Owner: "team-b", Size: 100, Mount: "/", LastUsed: now.Add(-time.Duration(ageH) * time.Hour), Dangling: true}
}

func allow(string) bool { return true }

func ptr(i scan.Item) *scan.Item { return &i }

func TestRecheckAxes(t *testing.T) {
	planned := vol("v", 48)
	for _, c := range []struct {
		name  string
		fresh *scan.Item
		want  string // substring of the reason, "" = eligible
	}{
		{"unchanged", ptr(planned), ""},
		{"gone", nil, "gone"},
		{"in use now", func() *scan.Item { i := planned; i.InUse = true; return &i }(), "in use"},
		{"used since", func() *scan.Item { i := planned; i.LastUsed = now.Add(-24 * time.Hour); return &i }(), "since the plan"},
		{"inside protect-recent now", func() *scan.Item { i := planned; i.LastUsed = now.Add(-time.Hour); return &i }(), "ago"},
		{"became partial", func() *scan.Item { i := planned; i.Partial = true; return &i }(), "unreadable"},
		{"keep rule now matches", func() *scan.Item {
			i := scan.Item{ID: "v", Name: "node:22", Ref: "node:22", Kind: scan.KindImage, Owner: "x", Size: 1, LastUsed: planned.LastUsed, Mount: "/"}
			return &i
		}(), "keep rule"},
		{"owner turned unknown", func() *scan.Item { i := planned; i.Owner = scan.OwnerUnknown; return &i }(), "owner unknown"},
	} {
		got := Recheck(planned, c.fresh, opts(), allow)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestRecheckDirsNeedAllowedPath(t *testing.T) {
	d := scan.Item{ID: "d", Name: "d", Kind: scan.KindDir, Path: "/var/lib/x/y", Owner: "t", Size: 1, Mount: "/", LastUsed: now.Add(-48 * time.Hour)}
	if r := Recheck(d, ptr(d), opts(), allow); r != "" {
		t.Fatal(r)
	}
	if r := Recheck(d, ptr(d), opts(), func(string) bool { return false }); !strings.Contains(r, "clean: true") {
		t.Fatalf("%q", r)
	}
	w := d
	w.LastUsed = now.Add(-30 * time.Hour)
	if r := Recheck(d, &w, opts(), allow); !strings.Contains(r, "written since") {
		t.Fatalf("%q", r)
	}
}

func TestAllowedPath(t *testing.T) {
	ok := AllowedPath([]string{"/var/lib/team-b-ci/*", "/srv/ci/data/ci-cache/athens"})
	for p, want := range map[string]bool{
		"/var/lib/team-b-ci/target":          true,
		"/srv/ci/data/ci-cache/athens":       true,
		"/var/lib/team-b-ci":                 false,
		"/var/lib/team-b-ci/a/b":             false,
		"/var/lib/team-b-ci/../../etc":       false,
		"/var/lib/team-b-ci/target/":         false,
		"/":                                  false,
		"/var":                               false,
		"relative/x":                         false,
		"/srv/ci/data/ci-cache/athens-other": false,
	} {
		if got := ok(p); got != want {
			t.Errorf("%q: %v want %v", p, got, want)
		}
	}
	if AllowedPath(nil)("/var/lib/x/y") {
		t.Fatal("no configured paths must allow nothing")
	}
	if AllowedPath([]string{"/*/*"})("/etc/x") {
		t.Fatal("depth guard: a path under 3 levels is never allowed")
	}
}

type fake struct {
	calls []string
	fail  string
}

func (f *fake) rec(s string) error {
	f.calls = append(f.calls, s)
	if f.fail == s {
		return errors.New("boom")
	}
	return nil
}
func (f *fake) RemoveImage(_ context.Context, r string) error  { return f.rec("img:" + r) }
func (f *fake) RemoveVolume(_ context.Context, n string) error { return f.rec("vol:" + n) }
func (f *fake) PruneBuildCache(_ context.Context, h int) error {
	return f.rec("prune:" + string(rune('0'+h%10)))
}
func (f *fake) RemoveDir(_ context.Context, p string) error { return f.rec("dir:" + p) }

func (f *fake) EvictDir(_ context.Context, p, mode string, cutoff time.Time) error {
	return f.rec("evict:" + mode + ":" + p + ":" + now.Sub(cutoff).String())
}

func clock() time.Time { return now }

func TestRunWithoutConfirmExecutesNothing(t *testing.T) {
	acts := []Action{{Kind: scan.KindVolume, Item: vol("a", 48)}, {Kind: scan.KindVolume, Item: vol("b", 48), Skip: "in use"}}
	f := &fake{}
	var log bytes.Buffer
	res := Run(context.Background(), acts, f, false, &log, clock)
	if len(f.calls) != 0 {
		t.Fatalf("dry run executed %v", f.calls)
	}
	if res[0].Outcome != "dry-run" || res[1].Outcome != "skipped" || strings.Count(log.String(), "\n") != 2 {
		t.Fatalf("%+v\n%s", res, log.String())
	}
}

func TestRunConfirmedExecutesOnlyEligibleAndLogsErrors(t *testing.T) {
	img := scan.Item{ID: "i", Name: "i", Kind: scan.KindImage, Ref: "r:1", Tags: []string{"r:1", "r:2"}}
	dir := scan.Item{ID: "d", Name: "d", Kind: scan.KindDir, Path: "/var/lib/x/y"}
	acts := []Action{
		{Kind: scan.KindImage, Item: img},
		{Kind: scan.KindVolume, Item: vol("skipme", 48), Skip: "used since the plan was made"},
		{Kind: scan.KindVolume, Item: vol("bad", 48)},
		{Kind: scan.KindDir, Item: dir},
		{Kind: scan.KindBuildCache, Item: scan.Item{Name: "x"}, Hours: 5},
	}
	f := &fake{fail: "vol:bad"}
	var log bytes.Buffer
	res := Run(context.Background(), acts, f, true, &log, clock)
	if got := strings.Join(f.calls, ","); got != "img:r:1,img:r:2,vol:bad,dir:/var/lib/x/y,prune:5" {
		t.Fatalf("calls %s", got)
	}
	var outs []string
	for _, r := range res {
		outs = append(outs, r.Outcome)
	}
	if strings.Join(outs, ",") != "done,skipped,error,done,done" || !strings.Contains(log.String(), `"detail":"boom"`) {
		t.Fatalf("%v\n%s", outs, log.String())
	}
}

func TestBuildFiltersAndCollapsesBuildCache(t *testing.T) {
	bc := func(id string, ageH int) scan.Item {
		return scan.Item{ID: id, Name: id, Kind: scan.KindBuildCache, Owner: "ci", Size: 10, Mount: "/", LastUsed: now.Add(-time.Duration(ageH) * time.Hour)}
	}
	picked := []plan.Candidate{
		{Item: vol("runner-t-project-1-cache-v1", 48), Reclaim: 100}, {Item: bc("b1", 30), Reclaim: 10}, {Item: bc("b2", 50), Reclaim: 10},
		{Item: vol("runner-t-project-1-cache-v2", 48), Reclaim: 100}, {Item: bc("b3", 40), Reclaim: 10},
	}
	fresh := &scan.Snapshot{Time: now, Items: []scan.Item{
		vol("runner-t-project-1-cache-v1", 48), bc("b1", 30), bc("b2", 50),
		func() scan.Item { i := vol("runner-t-project-1-cache-v2", 48); i.InUse = true; return i }(),
		func() scan.Item { i := bc("b3", 40); i.LastUsed = now.Add(-time.Hour); return i }(), // reused since
	}}
	acts := Build(picked, fresh, opts(), allow)
	var prune *Action
	skipped := 0
	for i := range acts {
		if acts[i].Kind == scan.KindBuildCache && acts[i].Skip == "" {
			prune = &acts[i]
		}
		if acts[i].Skip != "" {
			skipped++
		}
	}
	if prune == nil || prune.Hours != 30 || prune.Reclaim != 20 {
		t.Fatalf("prune %+v (newest eligible record is 30h old, two records 20 bytes)", prune)
	}
	if skipped != 2 {
		t.Fatalf("skipped %d: v2 in use and b3 reused must both be skipped", skipped)
	}
}

func TestVolumeSkip(t *testing.T) {
	extra := []*regexp.Regexp{regexp.MustCompile(`^scratch_`)}
	hex64 := strings.Repeat("ab12", 16)
	for _, c := range []struct {
		name  string
		allow bool
	}{
		{"runner-abc123-project-101-concurrent-0-cache-5f2e", true},
		{"runner-abc-project-1-cache-x", true},
		{hex64, true},
		{hex64[:63], false},  // 63 hex chars is a name, not an anonymous id
		{hex64 + "0", false}, // 65
		{strings.ToUpper(hex64), false},
		{"runner-abc-project-101-concurrent-0-build", false}, // runner volume but not a cache
		{"pgdata", false},
		{"shop_shop_dev_db_data", false},
		{"buildx_buildkit_ci0_state", false},
		{"my-cache", false},
		{"scratch_tmp", true}, // listed under apply.volumes
		{"xscratch_tmp", false},
	} {
		got := VolumeSkip(c.name, extra)
		if (got == "") != c.allow {
			t.Errorf("VolumeSkip(%q) = %q, allowed want %v", c.name, got, c.allow)
		}
		if got != "" && got != SkipNamedVolume {
			t.Errorf("reason %q", got)
		}
	}
	if VolumeSkip("scratch_tmp", nil) == "" {
		t.Error("without apply.volumes a custom name must be skipped")
	}
}

func TestVetoByKind(t *testing.T) {
	v := Veto(AllowedPath([]string{"/var/lib/ci-cache/*"}), nil)
	for _, c := range []struct {
		it   scan.Item
		want string // substring, "" = allowed
	}{
		{scan.Item{Kind: scan.KindDir, Path: "/var/lib/ci-cache/go"}, ""},
		{scan.Item{Kind: scan.KindDir, Path: "/srv/ci/data/guest-1.qcow2"}, "measure only"},
		{scan.Item{Kind: scan.KindVolume, Name: "pgdata"}, "may hold data"},
		{scan.Item{Kind: scan.KindVolume, Name: "runner-a-project-9-cache-z"}, ""},
		{scan.Item{Kind: scan.KindImage, Ref: "x:1"}, ""},
		{scan.Item{Kind: scan.KindBuildCache}, ""},
	} {
		got := v(c.it)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%+v: %q want %q", c.it, got, c.want)
		}
	}
}

func TestBuildNeverRemovesNamedVolumeEvenWithoutVeto(t *testing.T) {
	data := vol("pgdata", 48)
	cache := vol("runner-t-project-1-cache-ok", 48)
	fresh := &scan.Snapshot{Time: now, Items: []scan.Item{data, cache}}
	acts := Build([]plan.Candidate{{Item: data, Reclaim: 100}, {Item: cache, Reclaim: 100}}, fresh, opts(), allow)
	if !strings.Contains(acts[0].Skip, "named volume may hold data") || acts[1].Skip != "" {
		t.Fatalf("%+v", acts)
	}
}

func TestRecheckDirReusedMeasurementIsSkipped(t *testing.T) {
	d := scan.Item{ID: "d", Name: "d", Kind: scan.KindDir, Path: "/var/lib/x/y", Owner: "t", Size: 1, Mount: "/", LastUsed: now.Add(-48 * time.Hour)}
	r := d
	r.Reused, r.StaleReason = true, "io pressure 81%"
	if got := Recheck(d, &r, opts(), allow); !strings.Contains(got, "could not re-measure now: io pressure 81%") {
		t.Fatalf("%q", got)
	}
}

func TestCapReclaim(t *testing.T) {
	mk := func(sizes ...int64) []Action {
		var a []Action
		for i, n := range sizes {
			a = append(a, Action{Kind: scan.KindVolume, Item: vol(string(rune('a'+i)), 48), Reclaim: n})
		}
		return a
	}
	skips := func(a []Action) string {
		var b strings.Builder
		for _, x := range a {
			if x.Skip == "" {
				b.WriteString("run,")
			} else {
				b.WriteString("skip,")
			}
		}
		return b.String()
	}
	for _, c := range []struct {
		name  string
		sizes []int64
		max   int64
		want  string
	}{
		{"under the cap: all run", []int64{10, 10, 10}, 100, "run,run,run,"},
		{"reaching the cap exactly fits, the next does not", []int64{50, 50, 10}, 100, "run,run,skip,"},
		{"an item bigger than what is left is skipped", []int64{60, 60, 10}, 100, "run,skip,run,"},
		{"an item bigger than the whole cap never runs", []int64{500, 10}, 100, "skip,run,"},
		{"a later smaller item still fits", []int64{70, 40, 30, 5}, 100, "run,skip,run,skip,"},
		{"no cap", []int64{500, 500}, 0, "run,run,"},
	} {
		in := mk(c.sizes...)
		got := CapReclaim(in, c.max)
		if skips(got) != c.want {
			t.Errorf("%s: %s want %s", c.name, skips(got), c.want)
		}
		var total int64
		for _, x := range got {
			if x.Skip == "" {
				total += x.Reclaim
			} else if !strings.HasPrefix(x.Skip, OverMaxDelete) {
				t.Errorf("%s: reason %q", c.name, x.Skip)
			}
		}
		if c.max > 0 && total > c.max {
			t.Errorf("%s: planned reclaim %d is over the maximum %d", c.name, total, c.max)
		}
		if skips(in) != strings.Repeat("run,", len(in)) {
			t.Errorf("%s: input mutated", c.name)
		}
	}
	// an already skipped action neither counts nor changes its reason
	in := mk(80, 80, 80)
	in[0].Skip = "in use"
	got := CapReclaim(in, 100)
	if skips(got) != "skip,run,skip," || got[0].Skip != "in use" {
		t.Fatalf("%v %q", skips(got), got[0].Skip)
	}
}

func TestSummarize(t *testing.T) {
	var res []Result
	for i := 0; i < 60; i++ {
		res = append(res, Result{Action: "empty directory /d", Reclaim: 1 << 20, Outcome: "done"})
	}
	res = append(res, Result{Action: "docker volume rm 'x'", Reclaim: 5, Outcome: "error", Detail: "in use"},
		Result{Action: "empty directory /s", Outcome: "skipped"})
	la, ok := Summarize(res, now)
	if !ok || la.Done != 60 || la.Failed != 1 || la.Skipped != 1 || la.FreedBytes != 60<<20 {
		t.Fatalf("%+v", la)
	}
	if len(la.Actions) != 50 || !strings.HasPrefix(la.Actions[0], "failed: ") || !strings.HasPrefix(la.Actions[1], "done: ") {
		t.Fatalf("%d actions, first %q", len(la.Actions), la.Actions[0])
	}
	if _, ok := Summarize([]Result{{Outcome: "skipped"}, {Outcome: "dry-run"}}, now); ok {
		t.Fatal("a run that did nothing must not replace the last cleanup record")
	}
}

func TestDescribeDirSaysEmpty(t *testing.T) {
	a := Action{Kind: scan.KindDir, Item: scan.Item{Path: "/var/lib/x/y"}}
	if a.Describe() != "empty directory /var/lib/x/y" {
		t.Fatal(a.Describe())
	}
}

func evictItem(mode string, idle map[int]int64) scan.Item {
	it := scan.Item{ID: "dir:/c/go", Name: "go", Kind: scan.KindDir, Owner: "ci", Path: "/c/go", Mount: "/", Evict: mode,
		Size: 1000, LastUsed: now.Add(-5 * time.Minute)}
	for _, c := range scan.IdleCutoffs {
		h := int(c / time.Hour)
		it.Idle = append(it.Idle, scan.IdleBucket{Hours: h, Bytes: idle[h]})
	}
	return it
}

func TestBuildEvictGroupsBucketsIntoOneActionWithYoungestCutoff(t *testing.T) {
	planned := evictItem("files", map[int]int64{2: 900, 24: 800, 72: 700, 168: 600, 336: 300, 720: 100})
	picked := []plan.Candidate{
		{Item: planned, Cutoff: 720 * time.Hour, Reclaim: 100},
		{Item: planned, Cutoff: 336 * time.Hour, Reclaim: 200},
	}
	fresh := &scan.Snapshot{Time: now, Items: []scan.Item{evictItem("files", map[int]int64{2: 900, 24: 800, 72: 700, 168: 600, 336: 280, 720: 100})}}
	acts := Build(picked, fresh, opts(), allow)
	if len(acts) != 1 || acts[0].Skip != "" || acts[0].Cutoff != 336*time.Hour {
		t.Fatalf("%+v", acts)
	}
	if acts[0].Reclaim != 280 {
		t.Errorf("reclaim %d: want the fresh walk's bytes idle >= 14d, not a sum of buckets", acts[0].Reclaim)
	}
	f := &fake{}
	Run(context.Background(), acts, f, true, nil, clock)
	if got := strings.Join(f.calls, ","); got != "evict:files:/c/go:336h0m0s" {
		t.Errorf("calls %s", got)
	}
}

func TestRecheckEvictAxes(t *testing.T) {
	planned := evictItem("children", map[int]int64{2: 900, 24: 800, 72: 700, 168: 600, 336: 300, 720: 100})
	cut := 168 * time.Hour
	touched := evictItem("children", map[int]int64{2: 900, 24: 800, 72: 700, 168: 0, 336: 0, 720: 0})
	reused := planned
	reused.Reused = true
	other := planned
	other.Evict = "files"
	for _, c := range []struct {
		name   string
		fresh  *scan.Item
		cutoff time.Duration
		want   string
	}{
		{"hot item written seconds ago is fine", ptr(planned), cut, ""},
		{"nothing idle that long any more", &touched, cut, "no unit is idle"},
		{"could not re-measure", &reused, cut, "re-measure"},
		{"mode changed", &other, cut, "re-measure"},
		{"cutoff inside protect-recent", ptr(planned), time.Hour, "inside protect-recent"},
		{"gone", nil, cut, "gone"},
	} {
		got := RecheckCutoff(planned, c.fresh, c.cutoff, opts(), allow)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	if got := RecheckCutoff(planned, ptr(planned), cut, opts(), func(string) bool { return false }); !strings.Contains(got, "clean: true") {
		t.Errorf("path not allowed: %q", got)
	}
}

func TestEvictionsRecordsOnlyDoneActionsWithAMount(t *testing.T) {
	e := evictItem("files", nil)
	acts := []Action{
		{Kind: scan.KindDir, Item: e, Cutoff: 168 * time.Hour, Reclaim: 500},
		{Kind: scan.KindDir, Item: e, Cutoff: 24 * time.Hour, Reclaim: 100},                   // failed
		{Kind: scan.KindVolume, Item: vol("v", 48), Reclaim: 100},                             // whole item
		{Kind: scan.KindBuildCache, Item: scan.Item{Name: "build cache records"}, Reclaim: 9}, // no mount
		{Kind: scan.KindDir, Item: e, Cutoff: 720 * time.Hour, Reclaim: 7, Skip: "x"},         // skipped
	}
	res := []Result{{Outcome: "done"}, {Outcome: "error"}, {Outcome: "done"}, {Outcome: "done"}, {Outcome: "skipped"}}
	got := Evictions(acts, res, now)
	if len(got) != 2 || got[0].Hours != 168 || got[0].Bytes != 500 || got[1].Hours != 0 || got[1].Bytes != 100 {
		t.Fatalf("%+v", got)
	}
}

// A shared service is measure only, whatever else says it may go: apply must refuse it three ways.
func TestSharedServiceIsNeverCleaned(t *testing.T) {
	it := scan.Item{ID: "dir:/srv/ci/data/ci-cache/athens", Name: "athens", Kind: scan.KindDir, Owner: "ci-shared", Path: "/srv/ci/data/ci-cache/athens", Mount: "/srv/ci/data",
		Size: 100 << 30, LastUsed: now.Add(-1000 * time.Hour), Service: "athens"}
	o := opts()
	if why := plan.ProtectReason(it, o); !strings.Contains(why, "shared service") {
		t.Errorf("plan: %q", why)
	}
	if why := Veto(allow, nil)(it); !strings.Contains(why, "shared service") {
		t.Errorf("veto: %q", why)
	}
	if why := Recheck(it, ptr(it), o, allow); !strings.Contains(why, "shared service") {
		t.Errorf("recheck: %q", why)
	}
	if why := RecheckCutoff(it, ptr(it), 100*time.Hour, o, allow); !strings.Contains(why, "shared service") {
		t.Errorf("recheck of an evict action: %q", why)
	}
	// the same item without the flag, inside an allowed path, is cleanable: the flag is what protects it
	plain := it
	plain.Service = ""
	if why := Veto(allow, nil)(plain); why != "" {
		t.Errorf("control: %q", why)
	}
	// end to end: a pick of it becomes a skipped action, nothing runs
	picked := []plan.Candidate{{Item: it, Reclaim: it.Size}}
	acts := Build(picked, &scan.Snapshot{Time: now, Items: []scan.Item{it}}, o, allow)
	if len(acts) != 1 || acts[0].Skip == "" {
		t.Fatalf("%+v", acts)
	}
	var ex fake
	res := Run(context.Background(), acts, &ex, true, nil, func() time.Time { return now })
	if res[0].Outcome != "skipped" || len(ex.calls) != 0 {
		t.Fatalf("%+v calls %v", res, ex.calls)
	}
}

// An eviction records what it touched, so the page can tell which project's cache a cold build lost.
func TestEvictionsRecordWhatWasTouched(t *testing.T) {
	v := scan.Item{Name: "runner-tok-project-201-concurrent-0-cache-ab", Kind: scan.KindVolume, Owner: "acme/lint-bot", Labels: "project.id=201", Mount: "/", Ref: "x"}
	d := evictItem("files", nil)
	d.Name, d.Path, d.Owner = "go-build/build", "/c/go", "ci-shared"
	acts := []Action{{Kind: scan.KindVolume, Item: v, Reclaim: 10}, {Kind: scan.KindDir, Item: d, Cutoff: 24 * time.Hour, Reclaim: 20}}
	got := Evictions(acts, []Result{{Outcome: "done"}, {Outcome: "done"}}, now)
	if len(got) != 2 || got[0].ProjectID != "201" || got[0].Shared || got[0].Name != v.Name || got[0].Owner != "acme/lint-bot" {
		t.Fatalf("project volume: %+v", got)
	}
	if got[1].ProjectID != "" || !got[1].Shared || got[1].Path != "/c/go" || got[1].Name != "go-build/build" {
		t.Fatalf("shared cache: %+v", got[1])
	}
}
