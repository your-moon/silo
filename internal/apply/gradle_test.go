package apply

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

// A Gradle home evicted by unit: the stale cheap units go, the newest wrapper dist and version cache stay,
// the dependency downloads need eight times the idle time, and what is no unit is never touched.
func gradleHome(t *testing.T) string {
	h := time.Hour
	home := filepath.Join(t.TempDir(), "gradle-home-x")
	files := map[string]time.Duration{
		"caches/build-cache-1/old":            30 * 24 * h,
		"caches/build-cache-1/fresh":          1 * h,
		"wrapper/dists/gradle-8.9-bin/h/z":    30 * 24 * h,
		"wrapper/dists/gradle-8.10.2-bin/h/z": 20 * 24 * h, // the newest dist stays however old
		"caches/8.9/g/a":                      30 * 24 * h,
		"caches/8.10.2/g/a":                   20 * 24 * h, // the newest version stays
		"daemon/8.9/daemon.log":               30 * 24 * h,
		"caches/transforms-4/old/f":           30 * 24 * h,
		"caches/transforms-4/live/f":          1 * h,
		"caches/modules-2/files-2.1/a/b.jar":  20 * 24 * h, // 20 d / 8 = 2.5 d
		"native/lib":                          90 * 24 * h, // not a unit
		"gradle.properties":                   90 * 24 * h, // not a unit
		"caches/journal-1/file-access.bin":    90 * 24 * h, // not a unit
	}
	for rel, d := range files {
		p := filepath.Join(home, rel)
		write(t, p, 10)
		age(t, p, d)
	}
	// directories carry the age of their newest file, as a real home does
	filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			age(t, p, 90*24*h)
		}
		return nil
	})
	return home
}

func TestEvictGradleRemovesStaleUnitsByClass(t *testing.T) {
	home := gradleHome(t)
	// cutoff 7 d: build cache entries, dists, version caches, daemon dirs idle >= 7 d / 2 or 1x; modules need 56 d
	if err := evictDir(home, "gradle", evictNow.Add(-7*24*time.Hour), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	gone := []string{"caches/build-cache-1/old", "wrapper/dists/gradle-8.9-bin", "caches/8.9", "daemon/8.9", "caches/transforms-4/old"}
	stay := []string{"caches/build-cache-1/fresh", "wrapper/dists/gradle-8.10.2-bin", "caches/8.10.2", "caches/transforms-4/live",
		"caches/modules-2", "native/lib", "gradle.properties", "caches/journal-1/file-access.bin", "caches/build-cache-1", "caches"}
	for _, g := range gone {
		if exists(filepath.Join(home, g)) {
			t.Errorf("%s should be gone", g)
		}
	}
	for _, s := range stay {
		if !exists(filepath.Join(home, s)) {
			t.Errorf("%s must stay", s)
		}
	}
	// 3 d cutoff: modules-2 is idle 20 d / 8 = 2.5 d, so it still stays; 2 d: it goes
	if err := evictDir(home, "gradle", evictNow.Add(-3*24*time.Hour), evictNow, noMounts); err != nil || !exists(filepath.Join(home, "caches/modules-2")) {
		t.Fatalf("modules-2 must outlast a 3 d cutoff: %v", err)
	}
	if err := evictDir(home, "gradle", evictNow.Add(-2*24*time.Hour), evictNow, noMounts); err != nil || exists(filepath.Join(home, "caches/modules-2")) {
		t.Fatalf("modules-2 must go at a 2 d cutoff: %v", err)
	}
	if !exists(filepath.Join(home, "wrapper/dists/gradle-8.10.2-bin")) || !exists(filepath.Join(home, "caches/8.10.2")) {
		t.Fatal("the newest dist and version cache are never evicted")
	}
}

func TestEvictGradleRefusesWhatIsNoGradleHome(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "other/f"), 10)
	age(t, filepath.Join(root, "other/f"), 90*24*time.Hour)
	if err := evictDir(root, "gradle", evictNow, evictNow, noMounts); err == nil || !strings.Contains(err.Error(), "not a Gradle home") {
		t.Fatalf("err = %v", err)
	}
	if !exists(filepath.Join(root, "other/f")) {
		t.Fatal("nothing may be deleted")
	}
}

// A Gradle home that a running container has bind-mounted is never evicted in parts: the scan marks it in
// use, the plan veto refuses it and apply's re-check skips it even if the plan predates the container.
func TestGradleHomeBoundByRunningContainerIsNeverEvicted(t *testing.T) {
	old := time.Now().Add(-40 * 24 * time.Hour)
	base := t.TempDir()
	for _, name := range []string{"gradle-home-busy", "gradle-home-idle"} {
		p := filepath.Join(base, name, "caches", "build-cache-1", "e")
		write(t, p, 5000)
		for _, q := range []string{p, filepath.Dir(p), filepath.Join(base, name, "caches"), filepath.Join(base, name)} {
			os.Chtimes(q, old, old)
		}
	}
	containers := fmt.Sprintf(`[{"Id":"a","State":"running","Mounts":[{"Type":"bind","Source":%q}]}]`, filepath.Join(base, "gradle-home-busy"))
	cfg, err := config.Parse([]byte(fmt.Sprintf("caches:\n  - {name: g, path: %q, kind: job-cache, clean: true, evict: gradle, owner: o}\n", base+"/gradle-home-*")), true)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := scan.Run(context.Background(), scan.Options{Config: cfg, Socket: dockerSocket(t, t.TempDir(), containers),
		Pressure: func() (float64, bool) { return 0, false }, OwnPSI: func() (float64, bool) { return 0, false }})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]scan.Item{}
	for _, it := range snap.Items {
		if it.Kind == scan.KindDir {
			by[filepath.Base(it.Path)] = it
		}
	}
	busy, idle := by["gradle-home-busy"], by["gradle-home-idle"]
	if busy.Evict != "gradle" || idle.Evict != "gradle" || len(idle.Idle) == 0 {
		t.Fatalf("items %+v %+v warns %v", busy, idle, snap.Warns)
	}
	if !busy.InUse || idle.InUse {
		t.Fatalf("in use: busy %v idle %v", busy.InUse, idle.InUse)
	}
	o := plan.Options{Now: snap.Time, ProtectRecent: 2 * time.Hour, IncludeUnknown: true}
	allowed := AllowedPath(cfg.CleanPaths())
	planned := busy
	planned.InUse = false
	fresh := busy
	if got := Recheck(planned, &fresh, o, allowed); got != "in use by a running container" {
		t.Errorf("re-check of the bound home says %q", got)
	}
	fresh = idle
	if got := Recheck(idle, &fresh, o, allowed); got != "" {
		t.Errorf("re-check of the idle home says %q", got)
	}
	// the plan itself refuses the busy home
	p := plan.Build(&scan.Snapshot{Time: snap.Time, Disks: []scan.Disk{{Mount: "/", Size: 100e9, Used: 99e9, Free: 1e9}}, Items: []scan.Item{busy}},
		NewPolicy(cfg, nil).Options(plan.Options{Now: snap.Time, ProtectRecent: 2 * time.Hour}))
	if len(p.Disks) > 0 && len(p.Disks[0].Picked) != 0 {
		t.Errorf("the plan picked a bound Gradle home: %+v", p.Disks[0].Picked)
	}
}

// A directory that is no Gradle home falls back to whole, with a warning.
func TestScanGradleEntryThatIsNoHomeFallsBackToWholeWithWarning(t *testing.T) {
	base := t.TempDir()
	write(t, filepath.Join(base, "not-gradle", "f"), 100)
	write(t, filepath.Join(base, "real", "caches", "build-cache-1", "e"), 100)
	cfg, err := config.Parse([]byte(fmt.Sprintf("caches:\n  - {name: g, path: %q, kind: job-cache, clean: true, evict: gradle, owner: o}\n", base+"/*")), true)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := scan.Run(context.Background(), scan.Options{Config: cfg, Socket: dockerSocket(t, t.TempDir(), "[]"),
		Pressure: func() (float64, bool) { return 0, false }, OwnPSI: func() (float64, bool) { return 0, false }})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range snap.Items {
		if it.Kind != scan.KindDir {
			continue
		}
		switch filepath.Base(it.Path) {
		case "not-gradle":
			if it.Evict != "" {
				t.Errorf("not-gradle evict = %q, want whole", it.Evict)
			}
		case "real":
			if it.Evict != "gradle" {
				t.Errorf("real evict = %q", it.Evict)
			}
		}
	}
	warned := false
	for _, w := range snap.Warns {
		if strings.Contains(w, "not-gradle") && strings.Contains(w, "no caches/") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warns = %v", snap.Warns)
	}
}
