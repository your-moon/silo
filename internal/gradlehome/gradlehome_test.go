package gradlehome

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		rel, key string
		c        Class
		ok       bool
	}{
		{"caches/build-cache-1/abc123", "caches/build-cache-1/abc123", BuildCache, true},
		{"caches/build-cache-1", "", 0, false},
		{"caches/modules-2/files-2.1/x/y.jar", "caches/modules-2", Modules, true},
		{"caches/modules-2", "caches/modules-2", Modules, true},
		{"caches/transforms-3/aa11/transformed/z", "caches/transforms-3/aa11", Transforms, true},
		{"caches/jars-9/h/x.jar", "caches/jars-9/h", Transforms, true},
		{"caches/transforms-3", "", 0, false},
		{"caches/8.10.2/generated-gradle-jars/a.jar", "caches/8.10.2", Version, true},
		{"caches/journal-1/file-access.bin", "", 0, false},
		{"wrapper/dists/gradle-8.10.2-bin/hash/gradle-8.10.2/lib/a.jar", "wrapper/dists/gradle-8.10.2-bin", Dist, true},
		{"wrapper/dists", "", 0, false},
		{"daemon/8.10.2/daemon-1.out.log", "daemon/8.10.2", Daemon, true},
		{"daemon/other", "", 0, false},
		{"native/x", "", 0, false},
		{"jdks/x", "", 0, false},
		{"gradle.properties", "", 0, false},
	}
	for _, c := range cases {
		key, class, ok := Classify(c.rel)
		if key != c.key || ok != c.ok || (ok && class != c.c) {
			t.Errorf("Classify(%q) = %q %v %v, want %q %v %v", c.rel, key, class, ok, c.key, c.c, c.ok)
		}
	}
}

var now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func TestCandidatesKeepTheNewestDistAndVersion(t *testing.T) {
	h := time.Hour
	units := []Unit{
		{Key: "wrapper/dists/gradle-8.9-bin", Class: Dist, Newest: now.Add(-100 * h)},
		{Key: "wrapper/dists/gradle-8.10.2-bin", Class: Dist, Newest: now.Add(-5 * h)},
		{Key: "caches/8.9", Class: Version, Newest: now.Add(-90 * h)},
		{Key: "caches/8.10.2", Class: Version, Newest: now.Add(-1 * h)},
		{Key: "caches/modules-2", Class: Modules, Newest: now.Add(-1000 * h)},
		{Key: "caches/build-cache-1/a", Class: BuildCache, Newest: now.Add(-1000 * h)},
	}
	var got []string
	for _, u := range Candidates(units) {
		got = append(got, u.Key)
	}
	want := []string{"wrapper/dists/gradle-8.9-bin", "caches/8.9", "caches/modules-2", "caches/build-cache-1/a"}
	if len(got) != len(want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidates %v, want %v", got, want)
		}
	}
	// a lone version is the newest one: nothing of its class is a candidate
	if c := Candidates(units[:1]); len(c) != 0 {
		t.Fatalf("a lone dist must stay: %v", c)
	}
}

func TestIdleScalesByClassSoDownloadsGoLast(t *testing.T) {
	week := now.Add(-7 * 24 * time.Hour)
	b := Idle(Unit{Class: BuildCache, Newest: week}, now)
	m := Idle(Unit{Class: Modules, Newest: week}, now)
	if b != 7*24*time.Hour || m != 21*time.Hour {
		t.Fatalf("build cache idle %v, modules idle %v", b, m)
	}
	if Idle(Unit{Class: Modules}, now) < 1000*24*time.Hour {
		t.Fatal("a unit with no mtime is idle for ever")
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIsAndList(t *testing.T) {
	home := t.TempDir()
	if Is(home) {
		t.Fatal("an empty dir is no Gradle home")
	}
	for _, p := range []string{"caches/modules-2/f", "caches/8.10.2/f", "caches/build-cache-1/e1", "caches/transforms-4/h/f",
		"caches/journal-1/f", "wrapper/dists/gradle-8.10.2-bin/h/z", "daemon/8.10.2/log", "daemon/zzz/log", "native/x"} {
		write(t, filepath.Join(home, p))
	}
	if !Is(home) {
		t.Fatal("caches/ makes a Gradle home")
	}
	if !Is(func() string { d := t.TempDir(); os.MkdirAll(filepath.Join(d, "wrapper/dists"), 0o755); return d }()) {
		t.Fatal("wrapper/dists makes a Gradle home")
	}
	got := map[string]Class{}
	for _, u := range List(home) {
		got[u.Key] = u.Class
		// List and Classify must agree on what a unit is, or scan and apply would disagree
		if k, c, ok := Classify(u.Key + "/x"); !ok || k != u.Key || c != u.Class {
			if k2, c2, ok2 := Classify(u.Key); !ok2 || k2 != u.Key || c2 != u.Class {
				t.Errorf("Classify disagrees with List for %s", u.Key)
			}
		}
	}
	want := map[string]Class{"caches/modules-2": Modules, "caches/8.10.2": Version, "caches/build-cache-1/e1": BuildCache,
		"caches/transforms-4/h": Transforms, "wrapper/dists/gradle-8.10.2-bin": Dist, "daemon/8.10.2": Daemon}
	if len(got) != len(want) {
		t.Fatalf("units %v, want %v", got, want)
	}
	for k, c := range want {
		if got[k] != c {
			t.Errorf("unit %s = %v, want %v", k, got[k], c)
		}
	}
}

// A dist unzipped long ago but run by every build (its caches/<version> is fresh) is not idle; a dist whose
// version cache is stale is.
func TestDistUsesItsVersionCacheAge(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	old := now.Add(-90 * 24 * time.Hour)
	units := []Unit{
		{Key: "wrapper/dists/gradle-8.10.2-bin", Class: Dist, Newest: old},
		{Key: "wrapper/dists/gradle-8.14-all", Class: Dist, Newest: now.Add(-time.Hour)},
		{Key: "wrapper/dists/gradle-7.6-bin", Class: Dist, Newest: old},
		{Key: "caches/8.10.2", Class: Version, Newest: now.Add(-2 * time.Hour)},
		{Key: "caches/8.14", Class: Version, Newest: now.Add(-time.Hour)},
		{Key: "caches/7.6", Class: Version, Newest: old},
	}
	got := map[string]time.Duration{}
	for _, u := range Candidates(units) {
		got[u.Key] = Idle(u, now)
	}
	if d, ok := got["wrapper/dists/gradle-8.10.2-bin"]; !ok || d > 2*time.Hour {
		t.Errorf("8.10.2 dist idle %v (present %v), want about 1h: its version cache was used 2h ago", d, ok)
	}
	if d := got["wrapper/dists/gradle-7.6-bin"]; d < 30*24*time.Hour {
		t.Errorf("7.6 dist idle %v, want its 90 days", d)
	}
	if units[0].Newest != old {
		t.Error("Candidates changed the caller's slice")
	}
}
