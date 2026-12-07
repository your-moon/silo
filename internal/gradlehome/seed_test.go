package gradlehome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, p, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fakeHome(t *testing.T, root, name string, files map[string]string) string {
	h := filepath.Join(root, name)
	for rel, c := range files {
		put(t, filepath.Join(h, "caches", "modules-2", rel), c)
	}
	return h
}

func readFile(p string) string { b, _ := os.ReadFile(p); return string(b) }

func TestSeedBuildsUnionWithoutLocksAndFlipsCurrent(t *testing.T) {
	root := t.TempDir()
	a := fakeHome(t, root, "gradle-home-a", map[string]string{
		"files-2.1/org.x/lib/1.0/h1/lib-1.0.jar":  "A-lib",
		"files-2.1/org.x/lib/1.0/h1/lib-1.0.lock": "lock",
		"files-2.1/org.x/lib/1.0/h2/lib-1.0.pom":  "pom",
		"metadata-2.106/module-metadata.bin":      "meta-a",
		"gc.properties":                           "gc",
		"modules-2.lock":                          "lock",
	})
	fakeHome(t, root, "gradle-home-b", map[string]string{
		"files-2.1/org.y/other/2.0/h3/other-2.0.jar": "B-other",
		"files-2.1/org.x/lib/1.0/h1/lib-1.0.jar":     "A-lib",
		"metadata-2.106/module-metadata.bin":         "meta-b",
	})
	os.Chtimes(filepath.Join(a, "caches/modules-2/metadata-2.106"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	notGradle := filepath.Join(root, "gradle-home-empty")
	os.MkdirAll(notGradle, 0o755)
	to := filepath.Join(root, "ro")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	res, err := Seed(SeedOptions{From: []string{filepath.Join(root, "gradle-home-*")}, To: to, Now: now})
	if err != nil || res.Built != "20261206T120000Z" || len(res.Sources) != 2 {
		t.Fatalf("seed: %+v %v", res, err)
	}
	cur := filepath.Join(to, "current")
	if l, _ := os.Readlink(cur); l != "20261206T120000Z" {
		t.Fatalf("current -> %q", l)
	}
	ro := filepath.Join(cur, "modules-2")
	for rel, want := range map[string]string{
		"files-2.1/org.x/lib/1.0/h1/lib-1.0.jar":     "A-lib",
		"files-2.1/org.x/lib/1.0/h2/lib-1.0.pom":     "pom",
		"files-2.1/org.y/other/2.0/h3/other-2.0.jar": "B-other",
		"metadata-2.106/module-metadata.bin":         "meta-b", // the newest home's metadata, not a mix
	} {
		if got := readFile(filepath.Join(ro, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	for _, gone := range []string{"files-2.1/org.x/lib/1.0/h1/lib-1.0.lock", "gc.properties", "modules-2.lock"} {
		if _, err := os.Lstat(filepath.Join(ro, gone)); err == nil {
			t.Errorf("%s must not be in the read-only cache", gone)
		}
	}
	// the source is untouched
	if readFile(filepath.Join(a, "caches/modules-2/gc.properties")) != "gc" {
		t.Fatal("the source home was modified")
	}
	// no change since: nothing is built; --force builds anyway
	res, _ = Seed(SeedOptions{From: []string{filepath.Join(root, "gradle-home-*")}, To: to, Now: now.Add(48 * time.Hour)})
	if res.Built != "" || !strings.Contains(res.Skipped, "no source changed") {
		t.Fatalf("unchanged sources: %+v", res)
	}
	res, _ = Seed(SeedOptions{From: []string{filepath.Join(root, "gradle-home-*")}, To: to, Now: now.Add(48 * time.Hour), Force: true})
	if res.Built == "" {
		t.Fatalf("force: %+v", res)
	}
}

func TestSeedRebuildsOnlyWhenASourceChangedAndADayPassed(t *testing.T) {
	root := t.TempDir()
	h := fakeHome(t, root, "gradle-home-a", map[string]string{"files-2.1/g/a/1/h/a.jar": "x"})
	from, to := []string{filepath.Join(root, "gradle-home-*")}, filepath.Join(root, "ro")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if res, err := Seed(SeedOptions{From: from, To: to, Now: now, MinInterval: DefaultSeedEvery}); err != nil || res.Built == "" {
		t.Fatalf("first: %+v %v", res, err)
	}
	put(t, filepath.Join(h, "caches/modules-2/files-2.1/g/b/1/h/b.jar"), "y")
	if res, _ := Seed(SeedOptions{From: from, To: to, Now: now.Add(time.Hour), MinInterval: DefaultSeedEvery}); res.Built != "" || !strings.Contains(res.Skipped, "limit") {
		t.Fatalf("changed but inside a day: %+v", res)
	}
	res, _ := Seed(SeedOptions{From: from, To: to, Now: now.Add(25 * time.Hour), MinInterval: DefaultSeedEvery})
	if res.Built == "" {
		t.Fatalf("changed and a day later: %+v", res)
	}
	if readFile(filepath.Join(to, "current/modules-2/files-2.1/g/b/1/h/b.jar")) != "y" {
		t.Fatal("the new dependency is in the new generation")
	}
	if res, _ := Seed(SeedOptions{From: from, To: to, Now: now.Add(60 * time.Hour), MinInterval: DefaultSeedEvery}); res.Built != "" {
		t.Fatalf("unchanged a day later: %+v", res)
	}
}

func TestSeedKeepsTwoGenerationsAndNeverRemovesOneInUse(t *testing.T) {
	root := t.TempDir()
	h := fakeHome(t, root, "gradle-home-a", map[string]string{"files-2.1/g/a/1/h/a.jar": "x"})
	from, to := []string{filepath.Join(root, "gradle-home-*")}, filepath.Join(root, "ro")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var gens []string
	busy := ""
	for i := 0; i < 4; i++ {
		put(t, filepath.Join(h, "caches/modules-2/files-2.1/g/a/1/h", "f"+string(rune('a'+i))+".jar"), "n")
		os.Chtimes(filepath.Join(h, "caches/modules-2/files-2.1/g/a/1/h"), now.Add(time.Duration(i)*time.Hour), now.Add(time.Duration(i)*time.Hour))
		res, err := Seed(SeedOptions{From: from, To: to, Now: now.Add(time.Duration(i) * time.Hour), Force: true,
			InUse: func(p string) (bool, error) { return busy != "" && p == filepath.Join(to, busy), nil }})
		if err != nil || res.Built == "" {
			t.Fatalf("seed %d: %+v %v", i, res, err)
		}
		gens = append(gens, res.Built)
		if i == 0 {
			busy = res.Built // a running job has the first generation mounted
		}
	}
	exists := func(g string) bool { _, err := os.Stat(filepath.Join(to, g)); return err == nil }
	if !exists(gens[3]) || !exists(gens[2]) {
		t.Fatal("the current and the previous generation stay")
	}
	if exists(gens[1]) {
		t.Fatal("a generation older than the previous one goes when unused")
	}
	if !exists(gens[0]) {
		t.Fatal("a generation a container has mounted must stay")
	}
	// InUse nil (Docker could not be asked): nothing old is removed
	busy = ""
	res, _ := Seed(SeedOptions{From: from, To: to, Now: now.Add(10 * time.Hour), Force: true})
	if len(res.Removed) != 0 || !exists(gens[0]) {
		t.Fatalf("no in-use answer must keep old generations: %+v", res)
	}
}
