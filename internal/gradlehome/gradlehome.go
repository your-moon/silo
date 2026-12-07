// Package gradlehome knows the layout of a Gradle user home (GRADLE_USER_HOME) well enough to evict it in
// parts. Both the scan (which buckets the bytes by idle time) and apply (which deletes) use this one
// definition of a unit, so the page never promises what apply would not do.
package gradlehome

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Class is what a unit costs to refill. The multiplier turns its real idle time into the idle time the
// ranking sees: a unit that is dear to refill has to sit idle longer before it looks as stale as a cheap one.
type Class int

const (
	BuildCache Class = iota // caches/build-cache-1/<entry>: rebuilt by running the task
	Dist                    // wrapper/dists/<dist>: one download
	Version                 // caches/<gradle version>/: per-version scripts and metadata, regenerated
	Daemon                  // daemon/<version>/: logs and registry
	Transforms              // caches/transforms-*/<hash>, caches/jars-*/<hash>: regenerated from the downloads
	Modules                 // caches/modules-2: the dependency downloads, last
)

var mult = map[Class]float64{BuildCache: 1, Dist: 2, Version: 2, Daemon: 2, Transforms: 4, Modules: 8}

// Mult is the idle-time multiplier of the class.
func (c Class) Mult() float64 { return mult[c] }

func (c Class) String() string {
	return [...]string{"build-cache", "wrapper-dist", "version-cache", "daemon", "transforms", "modules"}[c]
}

// protected reports whether the newest unit of the class is never evicted (the version in use).
func (c Class) protected() bool { return c == Dist || c == Version }

// Unit is one piece of a home. Key is its path relative to the home.
type Unit struct {
	Key    string
	Class  Class
	Size   int64
	Newest time.Time // newest use inside; zero = no mtime to go by
}

var reVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*(-[A-Za-z0-9.+-]+)?$`)

// Is reports whether path is a Gradle user home: it has caches/ or wrapper/dists/.
func Is(path string) bool {
	return isDir(filepath.Join(path, "caches")) || isDir(filepath.Join(path, "wrapper", "dists"))
}

func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// Classify says which unit the path (relative to the home, slash separated) belongs to. ok is false for
// everything that is not a unit (native/, jdks/, journal-1, the unit parents themselves): never evicted.
func Classify(rel string) (key string, c Class, ok bool) {
	p := strings.Split(rel, "/")
	join := func(n int) string { return strings.Join(p[:n], "/") }
	switch p[0] {
	case "caches":
		if len(p) < 2 {
			return
		}
		switch n := p[1]; {
		case n == "modules-2":
			return join(2), Modules, true
		case strings.HasPrefix(n, "build-cache-") && len(p) >= 3:
			return join(3), BuildCache, true
		case (strings.HasPrefix(n, "transforms-") || strings.HasPrefix(n, "jars-")) && len(p) >= 3:
			return join(3), Transforms, true
		case reVersion.MatchString(n):
			return join(2), Version, true
		}
	case "wrapper":
		if len(p) >= 3 && p[1] == "dists" {
			return join(3), Dist, true
		}
	case "daemon":
		if len(p) >= 2 && reVersion.MatchString(p[1]) {
			return join(2), Daemon, true
		}
	}
	return
}

// List returns the keys of the units that exist in home, by reading the directories, without walking the
// units. A symlink is never a unit.
func List(home string) []Unit {
	var out []Unit
	add := func(dir string, c Class, match func(string) bool) {
		ents, err := os.ReadDir(filepath.Join(home, dir))
		if err != nil {
			return
		}
		for _, e := range ents {
			if e.Type()&os.ModeSymlink != 0 || (match != nil && !match(e.Name())) {
				continue
			}
			out = append(out, Unit{Key: dir + "/" + e.Name(), Class: c})
		}
	}
	add("wrapper/dists", Dist, nil)
	add("daemon", Daemon, reVersion.MatchString)
	ents, err := os.ReadDir(filepath.Join(home, "caches"))
	if err != nil {
		return out
	}
	for _, e := range ents {
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		n := e.Name()
		switch {
		case n == "modules-2":
			out = append(out, Unit{Key: "caches/modules-2", Class: Modules})
		case strings.HasPrefix(n, "build-cache-"):
			add("caches/"+n, BuildCache, nil)
		case strings.HasPrefix(n, "transforms-") || strings.HasPrefix(n, "jars-"):
			add("caches/"+n, Transforms, nil)
		case reVersion.MatchString(n):
			out = append(out, Unit{Key: "caches/" + n, Class: Version})
		}
	}
	return out
}

var reDist = regexp.MustCompile(`^wrapper/dists/gradle-(.+)-(bin|all)$`)

// liftDists gives each wrapper dist the last use of its version's caches/<version>/. Gradle never writes into
// an unpacked dist again, so the dist's own mtimes are its unzip date even when every build runs it; the
// version cache next to it is written by each build of that version. Returns a copy.
func liftDists(units []Unit) []Unit {
	ver := map[string]time.Time{}
	for _, u := range units {
		if u.Class == Version {
			ver[strings.TrimPrefix(u.Key, "caches/")] = u.Newest
		}
	}
	out := append([]Unit(nil), units...)
	for i, u := range out {
		if m := reDist.FindStringSubmatch(u.Key); u.Class == Dist && m != nil && ver[m[1]].After(u.Newest) {
			out[i].Newest = ver[m[1]]
		}
	}
	return out
}

// Candidates drops the units that are never evicted: the newest used wrapper dist and the newest used
// caches/<version> (a tie goes to the higher key). A dist's last use is its version cache's (liftDists).
func Candidates(units []Unit) []Unit {
	units = liftDists(units)
	newest := map[Class]int{}
	for i, u := range units {
		if !u.Class.protected() {
			continue
		}
		j, ok := newest[u.Class]
		if !ok || u.Newest.After(units[j].Newest) || (u.Newest.Equal(units[j].Newest) && u.Key > units[j].Key) {
			newest[u.Class] = i
		}
	}
	var out []Unit
	for i, u := range units {
		if j, ok := newest[u.Class]; ok && j == i {
			continue
		}
		out = append(out, u)
	}
	return out
}

// Idle is the idle time the ranking sees: the real one divided by the class multiplier. A unit with no
// mtime counts as idle for ever.
func Idle(u Unit, now time.Time) time.Duration {
	if u.Newest.IsZero() {
		return time.Duration(1<<62 - 1)
	}
	d := now.Sub(u.Newest)
	if d < 0 {
		d = 0
	}
	return time.Duration(float64(d) / u.Class.Mult())
}

// EffectiveNewest is the Newest the idle buckets are filled with: now - Idle.
func EffectiveNewest(u Unit, now time.Time) time.Time {
	if u.Newest.IsZero() {
		return time.Time{}
	}
	return now.Add(-Idle(u, now))
}
