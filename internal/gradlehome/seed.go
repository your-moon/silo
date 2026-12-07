package gradlehome

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A read-only dependency cache (GRADLE_RO_DEP_CACHE) is the one cache Gradle lets machines share: a
// directory holding modules-2/ with the downloaded dependencies, which a build reads before it downloads.
// Seed builds one per host from the host's own Gradle homes:
//
//	<to>/<timestamp>/modules-2/{files-2.1,metadata-*}   a generation, built aside and renamed in
//	<to>/current -> <timestamp>                          flipped atomically
//
// Jobs mount <to>/current read-only. The two newest generations are kept; older ones go unless a running
// container has one mounted.

const (
	seedStateFile = ".seed.json"
	genLayout     = "20060102T150405Z"
	// DefaultSeedEvery is how often the apply timer may rebuild the cache: at most daily, and only when a
	// source home changed.
	DefaultSeedEvery = 24 * time.Hour
)

// SeedOptions say what to build. InUse tells whether a running container has the path mounted; nil or an
// error keeps every old generation.
type SeedOptions struct {
	From        []string // globs of Gradle homes
	To          string
	Now         time.Time
	MinInterval time.Duration // skip when the last build is younger (0: no limit)
	Force       bool          // build even when no source changed (and ignore MinInterval)
	InUse       func(path string) (bool, error)
}

// SeedResult says what a call did.
type SeedResult struct {
	Skipped string   // why nothing was built, empty when a generation was
	Built   string   // the new generation's directory name
	Sources []string // homes that had a modules-2
	Files   int      // files in the generation
	Removed []string // old generations deleted
	Kept    []string // old generations kept because a container has them mounted
}

type seedState struct {
	Time        time.Time `json:"time"`
	Fingerprint string    `json:"fingerprint"`
}

// Seed builds a new generation when a source changed (and MinInterval has passed), flips current to it and
// prunes the old ones.
func Seed(o SeedOptions) (SeedResult, error) {
	var res SeedResult
	if o.To == "" || !filepath.IsAbs(o.To) {
		return res, errors.New("seed: --to must be an absolute directory")
	}
	homes := sourceHomes(o.From)
	res.Sources = homes
	if len(homes) == 0 {
		res.Skipped = "no source Gradle home has caches/modules-2"
		return res, nil
	}
	var st seedState
	if b, err := os.ReadFile(filepath.Join(o.To, seedStateFile)); err == nil {
		json.Unmarshal(b, &st)
	}
	fp := fingerprint(homes)
	if !o.Force {
		if o.MinInterval > 0 && !st.Time.IsZero() && o.Now.Sub(st.Time) < o.MinInterval {
			res.Skipped = "built " + o.Now.Sub(st.Time).Round(time.Minute).String() + " ago, limit " + o.MinInterval.String()
			return res, nil
		}
		if st.Fingerprint == fp {
			res.Skipped = "no source changed since the last build"
			return res, nil
		}
	}
	if err := os.MkdirAll(o.To, 0o755); err != nil {
		return res, err
	}
	gen := o.Now.UTC().Format(genLayout)
	final := filepath.Join(o.To, gen)
	if _, err := os.Lstat(final); err == nil {
		res.Skipped = "generation " + gen + " exists (two builds in one second)"
		return res, nil
	}
	tmp, err := os.MkdirTemp(o.To, ".tmp-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(tmp)
	n, err := buildGeneration(homes, filepath.Join(tmp, "modules-2"))
	if err != nil {
		return res, err
	}
	res.Files = n
	if n == 0 {
		res.Skipped = "the source homes hold no downloaded dependencies yet"
		return res, nil
	}
	if err := os.Rename(tmp, final); err != nil {
		return res, err
	}
	if err := os.Chmod(final, 0o755); err != nil {
		return res, err
	}
	prev := readCurrent(o.To)
	if err := flipCurrent(o.To, gen); err != nil {
		return res, err
	}
	res.Built = gen
	b, _ := json.Marshal(seedState{Time: o.Now, Fingerprint: fp})
	if err := os.WriteFile(filepath.Join(o.To, seedStateFile), b, 0o644); err != nil {
		return res, err
	}
	res.Removed, res.Kept = prune(o, gen, prev)
	return res, nil
}

func sourceHomes(globs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range globs {
		ms, _ := filepath.Glob(g)
		for _, m := range ms {
			if seen[m] || !isDir(filepath.Join(m, "caches", "modules-2", "files-2.1")) {
				continue
			}
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// fingerprint changes when a dependency is added to or removed from any source: the directory count and the
// newest directory mtime under files-2.1 (a file lands in a directory, which moves its mtime), per home.
func fingerprint(homes []string) string {
	var parts []string
	for _, h := range homes {
		var dirs int
		var newest time.Time
		filepath.WalkDir(filepath.Join(h, "caches", "modules-2", "files-2.1"), func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			dirs++
			if fi, err := d.Info(); err == nil && fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
			return nil
		})
		parts = append(parts, fmt.Sprintf("%s:%d:%d", h, dirs, newest.UnixNano()))
	}
	return strings.Join(parts, "|")
}

func skipName(n string) bool { return strings.HasSuffix(n, ".lock") || n == "gc.properties" }

// buildGeneration fills dst (…/modules-2) with the union of the homes' files-2.1 (first home wins; the path
// holds the content's hash, so the same path is the same file) and, per metadata-* name, the newest home's
// copy. Immutable dependency files are hard linked when the filesystem allows, metadata is copied.
func buildGeneration(homes []string, dst string) (int, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	n := 0
	metaFrom := map[string]string{} // metadata-2.106 -> home with the newest
	metaTime := map[string]time.Time{}
	for _, h := range homes {
		src := filepath.Join(h, "caches", "modules-2")
		c, err := copyTree(filepath.Join(src, "files-2.1"), filepath.Join(dst, "files-2.1"), true)
		if err != nil {
			return n, err
		}
		n += c
		ents, _ := os.ReadDir(src)
		for _, e := range ents {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "metadata-") {
				continue
			}
			if fi, err := os.Stat(filepath.Join(src, e.Name())); err == nil && fi.ModTime().After(metaTime[e.Name()]) {
				metaTime[e.Name()], metaFrom[e.Name()] = fi.ModTime(), h
			}
		}
	}
	for name, h := range metaFrom {
		c, err := copyTree(filepath.Join(h, "caches", "modules-2", name), filepath.Join(dst, name), false)
		if err != nil {
			return n, err
		}
		n += c
	}
	return n, nil
}

// copyTree copies the regular files under src to dst, skipping lock files and gc.properties and anything
// that exists already. link: try a hard link first.
func copyTree(src, dst string, link bool) (int, error) {
	n := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case !d.Type().IsRegular() || skipName(d.Name()):
			return nil
		}
		if _, err := os.Lstat(target); err == nil {
			return nil
		}
		if link && os.Link(p, target) == nil {
			n++
			return nil
		}
		if err := copyFile(p, target); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func readCurrent(to string) string {
	t, err := os.Readlink(filepath.Join(to, "current"))
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

// flipCurrent points <to>/current at gen with one rename, so a reader sees the old or the new generation.
func flipCurrent(to, gen string) error {
	tmp := filepath.Join(to, ".current-"+gen)
	os.Remove(tmp)
	if err := os.Symlink(gen, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(to, "current")); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// prune keeps the new generation and the one current pointed at before, and deletes the rest unless a
// running container has it mounted (or that cannot be told).
func prune(o SeedOptions, newGen, prev string) (removed, kept []string) {
	ents, _ := os.ReadDir(o.To)
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if _, err := time.Parse(genLayout, name); err != nil || name == newGen || name == prev {
			continue
		}
		p := filepath.Join(o.To, name)
		if o.InUse == nil {
			kept = append(kept, name)
			continue
		}
		if busy, err := o.InUse(p); err != nil || busy {
			kept = append(kept, name)
			continue
		}
		if os.RemoveAll(p) == nil {
			removed = append(removed, name)
		}
	}
	return
}
