package apply

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/gradlehome"
	"github.com/your-moon/silo/internal/scan"
)

// Real executes through the Docker Engine API on the unix socket and the
// local filesystem. Docker refuses to remove an image or volume that is in
// use, which is a second safety net behind the re-check.
type Real struct{ API *scan.APIClient }

func (r Real) RemoveImage(ctx context.Context, ref string) error {
	_, err := r.API.Do(ctx, http.MethodDelete, "/images/"+url.PathEscape(ref)+"?force=false&noprune=false")
	return err
}

func (r Real) RemoveVolume(ctx context.Context, name string) error {
	_, err := r.API.Do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name)+"?force=false")
	return err
}

func (r Real) PruneBuildCache(ctx context.Context, hours int) error {
	f := url.QueryEscape(fmt.Sprintf(`{"until":["%dh"]}`, hours))
	_, err := r.API.Do(ctx, http.MethodPost, "/build/prune?filters="+f)
	return err
}

// RemoveDir empties path: it deletes the directory's children and keeps the
// directory itself, with its mode and owner untouched. Cache dirs are often
// bind-mount sources owned by the runner user, so removing one would break the
// mount and the owner. It refuses a symlink and any directory with another
// filesystem mounted below it. Symlinks inside are unlinked, never followed.
//
// Every delete goes through an os.Root opened on the directory (see openPlainDir): a CI job that owns a
// directory below the cache can swap it for a symlink between the scan and the delete, and a delete by path
// would follow that link out of the cache. Through the Root a name that leaves it is refused.
func (Real) RemoveDir(_ context.Context, path string) error {
	return emptyDir(path, mountsUnder)
}

// Test hooks: called right before a delete (with the name relative to the root) and right after the Lstat of
// openPlainDir, so a test can swap a path for a symlink at the moment a race would.
var (
	hookBeforeDelete func(rel string)
	hookAfterLstat   func()
)

// openPlainDir opens path as the root every delete below it goes through. path must be a plain directory, not
// a symlink, and the directory that was opened must be the one Lstat saw: a swap between the two is refused.
func openPlainDir(path string) (*os.Root, os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil, fmt.Errorf("%s is not a plain directory", path)
	}
	if hookAfterLstat != nil {
		hookAfterLstat()
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, nil, err
	}
	rfi, err := root.Stat(".")
	if err != nil || !os.SameFile(fi, rfi) {
		root.Close()
		return nil, nil, fmt.Errorf("%s changed while it was opened", path)
	}
	return root, fi, nil
}

// removeAll deletes rel (a name below root) and what is in it; a symlink is unlinked, never followed, and a
// name whose parents lead out of the root is refused.
func removeAll(root *os.Root, rel string) error {
	if hookBeforeDelete != nil {
		hookBeforeDelete(rel)
	}
	return root.RemoveAll(rel)
}

func remove(root *os.Root, rel string) error {
	if hookBeforeDelete != nil {
		hookBeforeDelete(rel)
	}
	return root.Remove(rel)
}

// listNames is the sorted names directly in dir (relative to root).
func listNames(root *os.Root, dir string) ([]string, error) {
	d, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

func emptyDir(path string, mounts func(string) ([]string, error)) error {
	root, _, err := openPlainDir(path)
	if err != nil {
		return err
	}
	defer root.Close()
	under, err := mounts(path)
	if err != nil {
		return fmt.Errorf("cannot check mounts under %s: %w", path, err)
	}
	if len(under) > 0 {
		return fmt.Errorf("%s has a mount below it (%s)", path, under[0])
	}
	names, err := listNames(root, ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		if err := removeAll(root, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func mountsUnder(path string) ([]string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		m := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(f[4])
		if strings.HasPrefix(m, strings.TrimSuffix(path, "/")+"/") {
			out = append(out, m)
		}
	}
	return out, nil
}

// EvictDir deletes the idle units of path and nothing else. mode children:
// each direct child whose newest mtime inside is at or before cutoff goes
// (RemoveAll, symlinks unlinked and never followed). mode files: each regular
// file at or before cutoff is unlinked, then directories that deletion left
// empty are removed, never path itself. It refuses what emptyDir refuses and
// never crosses onto another filesystem. mode checkouts: each git checkout (a directory holding .git, found
// at any depth and not looked into) whose newest mtime inside is at or before cutoff goes; namespace directories that
// leaves empty are removed, never the directories directly under path (a runner's slots) nor path itself.
func (Real) EvictDir(ctx context.Context, path, mode string, cutoff time.Time) error {
	return evictDirCtx(ctx, path, mode, cutoff, time.Now(), mountsUnder)
}

func evictDir(path, mode string, cutoff, now time.Time, mounts func(string) ([]string, error)) error {
	return evictDirCtx(context.Background(), path, mode, cutoff, now, mounts)
}

func evictDirCtx(ctx context.Context, path, mode string, cutoff, now time.Time, mounts func(string) ([]string, error)) error {
	root, fi, err := openPlainDir(path)
	if err != nil {
		return err
	}
	defer root.Close()
	under, err := mounts(path)
	if err != nil {
		return fmt.Errorf("cannot check mounts under %s: %w", path, err)
	}
	if len(under) > 0 {
		return fmt.Errorf("%s has a mount below it (%s)", path, under[0])
	}
	rst, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no stat info", path)
	}
	dev := uint64(rst.Dev)
	switch mode {
	case "children":
		return evictChildren(root, cutoff, dev)
	case "files":
		return evictFiles(ctx, root, cutoff, dev)
	case "checkouts":
		return evictCheckouts(root, path, cutoff, dev)
	case "gradle":
		return evictGradle(root, path, cutoff, now, dev)
	}
	return fmt.Errorf("unknown evict mode %q", mode)
}

func sameDev(fi os.FileInfo, dev uint64) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Dev) == dev
}

// newestInside is the unit's newest mtime: the same rule the scan used to
// bucket it (symlinks have no mtime to go by, other filesystems are skipped).
// It reads through the root, like the delete that follows.
func newestInside(root *os.Root, child string, dev uint64) (time.Time, error) {
	var newest time.Time
	if fi, err := root.Lstat(child); err != nil {
		return newest, err
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return scan.UsedAt(fi), nil
	}
	err := fs.WalkDir(root.FS(), child, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() && !sameDev(fi, dev) {
			return fs.SkipDir
		}
		if used := scan.UsedAt(fi); fi.Mode()&os.ModeSymlink == 0 && used.After(newest) {
			newest = used
		}
		return nil
	})
	return newest, err
}

func evictChildren(root *os.Root, cutoff time.Time, dev uint64) error {
	names, err := listNames(root, ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		newest, err := newestInside(root, name, dev)
		if err != nil { // unreadable somewhere inside: do not guess its age
			errs = append(errs, err)
			continue
		}
		if newest.After(cutoff) {
			continue
		}
		if err := removeAll(root, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func evictFiles(ctx context.Context, root *os.Root, cutoff time.Time, dev uint64) error {
	var errs []error
	parents := map[string]bool{}
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
		}
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if d.IsDir() {
			if p != "." && !sameDev(fi, dev) {
				return fs.SkipDir
			}
			return nil
		}
		if !fi.Mode().IsRegular() || scan.UsedAt(fi).After(cutoff) {
			return nil
		}
		if err := remove(root, p); err != nil {
			errs = append(errs, err)
			return nil
		}
		parents[path.Dir(p)] = true
		return nil
	})
	if err != nil {
		errs = append(errs, err)
	}
	// Directories the deletions emptied, deepest first; Remove refuses a non-empty one.
	dirs := make([]string, 0, len(parents))
	for d := range parents {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		for d != "." {
			if remove(root, d) != nil {
				break
			}
			d = path.Dir(d)
		}
	}
	return errors.Join(errs...)
}

// evictCheckouts removes the stale checkouts under root (rootPath is its path, for scan.IsCheckout). A directory
// that is not a checkout is only walked through (never removed while anything is left in it); a checkout is
// judged and removed as a whole and its insides are never looked at for another .git. Symlinks and other
// filesystems are left alone.
func evictCheckouts(root *os.Root, rootPath string, cutoff time.Time, dev uint64) error {
	var errs []error
	var gone []string // parents of removed checkouts, relative to root
	var walk func(dir string)
	walk = func(dir string) {
		names, err := listNames(root, dir)
		if err != nil {
			errs = append(errs, err)
			return
		}
		for _, name := range names {
			child := path.Join(dir, name)
			fi, err := root.Lstat(child)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !fi.IsDir() || !sameDev(fi, dev) { // a symlink is not a directory to Lstat
				continue
			}
			if !scan.IsCheckout(filepath.Join(rootPath, child)) {
				walk(child)
				continue
			}
			newest, err := newestInside(root, child, dev)
			if err != nil { // unreadable somewhere inside: do not guess its age
				errs = append(errs, err)
				continue
			}
			if newest.After(cutoff) {
				continue
			}
			if err := removeAll(root, child); err != nil {
				errs = append(errs, err)
				continue
			}
			gone = append(gone, dir)
		}
	}
	walk(".")
	sort.Slice(gone, func(i, j int) bool { return len(gone[i]) > len(gone[j]) })
	// The directories directly under the cache path (the runner's slots) are the runner's own and stay;
	// only the namespace directories below them are removed once empty.
	for _, d := range gone {
		for path.Dir(d) != "." && d != "." {
			if remove(root, d) != nil { // refuses a directory that still holds something
				break
			}
			d = path.Dir(d)
		}
	}
	return errors.Join(errs...)
}

// evictGradle removes the units of a Gradle home whose idle time, as the ranking sees it (gradlehome.Idle: the
// real idle time over the class multiplier), is at least now-cutoff. The newest used wrapper dist and version
// cache stay. A home that is no Gradle home is refused. A unit whose age cannot be read is not guessed at, and a
// class whose "newest" rule needs every member is skipped when one is unreadable.
func evictGradle(root *os.Root, rootPath string, cutoff, now time.Time, dev uint64) error {
	if !gradlehome.Is(rootPath) {
		return fmt.Errorf("%s is not a Gradle home (no caches/ or wrapper/dists/)", rootPath)
	}
	idle := now.Sub(cutoff)
	var errs []error
	var all []gradlehome.Unit
	bad := map[gradlehome.Class]bool{}
	for _, u := range gradlehome.List(rootPath) {
		newest, err := newestInside(root, u.Key, dev)
		if err != nil {
			errs = append(errs, err)
			bad[u.Class] = true
			continue
		}
		u.Newest = newest
		all = append(all, u)
	}
	for _, u := range gradlehome.Candidates(all) {
		if bad[u.Class] && (u.Class == gradlehome.Dist || u.Class == gradlehome.Version) {
			continue
		}
		if gradlehome.Idle(u, now) < idle {
			continue
		}
		if err := removeAll(root, u.Key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
