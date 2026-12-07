package scan

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charlievieth/fastwalk"

	"github.com/your-moon/silo/internal/gradlehome"
)

type DirStat struct {
	Size    int64 // allocated bytes (st_blocks * 512)
	Files   int64
	Newest  time.Time
	Errors  int64
	Partial bool
	Cut     bool         // the walk was stopped by its context; Size is a lower bound
	Idle    []IdleBucket // evict children|files: bytes idle for >= each cutoff, from the same walk
	// Checkouts (evict checkouts): every git checkout found, relative to root, largest first, at most MaxCheckouts.
	Checkouts []Checkout
}

// MaxCheckouts caps the checkouts one directory reports.
const MaxCheckouts = 300

// WalkDir measures root without following symlinks or leaving root's
// filesystem; hard-linked files are counted once.
func WalkDir(root string, workers int) (DirStat, error) {
	return WalkDirCtx(context.Background(), root, workers, "", time.Time{})
}

// WalkDirCtx is WalkDir that stops when ctx is done and returns what it has
// counted so far, marked Partial (a lower bound) and Cut.
// evict "children" or "files" also records the idle buckets as of now.
func WalkDirCtx(ctx context.Context, root string, workers int, evict string, now time.Time) (DirStat, error) {
	return walkDir(ctx, root, workers, evict, now, func(st *syscall.Stat_t, _ string) uint64 { return uint64(st.Dev) })
}

// IsCheckout reports whether dir is a git checkout: a directory holding a .git entry (a directory, or the
// file a worktree or submodule has). It is the one definition of an evict-checkouts unit, used by the scan
// and by apply.
func IsCheckout(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// checkoutUnits finds, while the walk runs, the checkout each path belongs to. The walk shows a directory
// before anything in it, so a path's checkout is its topmost ancestor already registered; a directory
// outside every checkout is looked at once for a .git. Nothing inside a checkout is looked at for one.
type checkoutUnits struct {
	mu    sync.Mutex
	roots map[string]*Unit
	root  string
}

func (c *checkoutUnits) of(path string, isDir bool) *Unit {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := path; p != c.root && len(p) > len(c.root); p = filepath.Dir(p) {
		if u, ok := c.roots[p]; ok {
			return u
		}
	}
	if isDir && path != c.root && IsCheckout(path) {
		u := &Unit{}
		c.roots[path] = u
		return u
	}
	return nil
}

// walkDir takes devOf so a test can make a subdirectory look like another filesystem.
func walkDir(ctx context.Context, root string, workers int, evict string, now time.Time, devOf func(*syscall.Stat_t, string) uint64) (DirStat, error) {
	fi, err := os.Lstat(root)
	if err != nil {
		return DirStat{}, err
	}
	rst, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return DirStat{}, os.ErrInvalid
	}
	if !fi.IsDir() { // a single file (a VM disk image, a swap file): nothing to walk
		return DirStat{Size: int64(rst.Blocks) * 512, Files: 1, Newest: fi.ModTime()}, nil
	}
	rootDev := devOf(rst, root)
	var (
		size, files, errs, newest atomic.Int64
		mu                        sync.Mutex
		seen                      = map[[2]uint64]bool{}
		acc                       idleAcc
		units                     = map[string]*Unit{} // children mode: one per direct child
		prefix                    = strings.TrimSuffix(root, "/") + "/"
		checkouts                 = &checkoutUnits{roots: map[string]*Unit{}, root: root}
		gunits                    = map[string]*gradlehome.Unit{} // gradle mode: one per Gradle unit
	)
	conf := &fastwalk.Config{NumWorkers: workers}
	err = fastwalk.Walk(conf, root, func(path string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			errs.Add(1)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			errs.Add(1)
			return nil
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if d.IsDir() && path != root && devOf(st, path) != rootDev {
			return filepath.SkipDir
		}
		if st.Nlink > 1 && !fi.IsDir() {
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			mu.Lock()
			dup := seen[key]
			seen[key] = true
			mu.Unlock()
			if dup {
				return nil
			}
		}
		size.Add(int64(st.Blocks) * 512)
		if fi.Mode().IsRegular() {
			files.Add(1)
		}
		isLink := fi.Mode()&os.ModeSymlink != 0
		switch {
		case evict == "files" && fi.Mode().IsRegular():
			acc.add(Unit{Size: int64(st.Blocks) * 512, Newest: UsedAt(fi)}, now)
		case evict == "children" && path != root:
			key, _, _ := strings.Cut(strings.TrimPrefix(path, prefix), "/")
			mu.Lock()
			u := units[key]
			if u == nil {
				u = &Unit{}
				units[key] = u
			}
			u.Size += int64(st.Blocks) * 512
			if used := UsedAt(fi); !isLink && used.After(u.Newest) {
				u.Newest = used
			}
			mu.Unlock()
		case evict == "gradle" && path != root:
			if key, class, ok := gradlehome.Classify(strings.TrimPrefix(path, prefix)); ok {
				mu.Lock()
				u := gunits[key]
				if u == nil {
					u = &gradlehome.Unit{Key: key, Class: class}
					gunits[key] = u
				}
				u.Size += int64(st.Blocks) * 512
				if used := UsedAt(fi); !isLink && used.After(u.Newest) {
					u.Newest = used
				}
				mu.Unlock()
			}
		case evict == "checkouts":
			if u := checkouts.of(path, d.IsDir()); u != nil {
				mu.Lock()
				u.Size += int64(st.Blocks) * 512
				if used := UsedAt(fi); !isLink && used.After(u.Newest) {
					u.Newest = used
				}
				mu.Unlock()
			}
		}
		if !isLink {
			mt := UsedAt(fi).UnixNano()
			for {
				cur := newest.Load()
				if mt <= cur || newest.CompareAndSwap(cur, mt) {
					break
				}
			}
		}
		return nil
	})
	cut := ctx.Err() != nil
	if err != nil && !cut {
		errs.Add(1)
	}
	d := DirStat{Cut: cut, Size: size.Load(), Files: files.Load(), Errors: errs.Load()}
	if evict == "children" {
		for _, u := range units {
			acc.add(*u, now)
		}
	}
	if evict == "gradle" {
		all := make([]gradlehome.Unit, 0, len(gunits))
		for _, u := range gunits {
			all = append(all, *u)
		}
		for _, u := range gradlehome.Candidates(all) {
			acc.add(Unit{Size: u.Size, Newest: gradlehome.EffectiveNewest(u, now)}, now)
		}
	}
	if evict == "checkouts" {
		for p, u := range checkouts.roots {
			acc.add(*u, now)
			d.Checkouts = append(d.Checkouts, Checkout{Path: strings.TrimPrefix(p, prefix), Size: u.Size, LastUsed: u.Newest})
		}
		sort.Slice(d.Checkouts, func(i, j int) bool {
			if d.Checkouts[i].Size != d.Checkouts[j].Size {
				return d.Checkouts[i].Size > d.Checkouts[j].Size
			}
			return d.Checkouts[i].Path < d.Checkouts[j].Path
		})
		if len(d.Checkouts) > MaxCheckouts {
			d.Checkouts = d.Checkouts[:MaxCheckouts]
		}
	}
	if evict == "children" || evict == "files" || evict == "checkouts" || evict == "gradle" {
		d.Idle = acc.buckets()
	}
	if n := newest.Load(); n > 0 {
		d.Newest = time.Unix(0, n)
	}
	d.Partial = d.Errors > 0 || cut
	return d, nil
}
