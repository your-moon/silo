package scan

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const statfsTimeout = 3 * time.Second

type statfsFn func(path string, sf *syscall.Statfs_t) error

// statfsWithTimeout runs fn in a goroutine: a hung network mount must cost one
// warning, not the whole scan.
func statfsWithTimeout(fn statfsFn, path string, timeout time.Duration) (syscall.Statfs_t, error) {
	type res struct {
		sf  syscall.Statfs_t
		err error
	}
	ch := make(chan res, 1)
	go func() {
		var sf syscall.Statfs_t
		err := fn(path, &sf)
		ch <- res{sf, err}
	}()
	select {
	case r := <-ch:
		return r.sf, r.err
	case <-time.After(timeout):
		return syscall.Statfs_t{}, fmt.Errorf("statfs timed out after %v", timeout)
	}
}

// disksFromMounts stats each mount with its own timeout; a mount that fails
// or times out becomes a warning and the others are still listed.
func disksFromMounts(mounts []mountEntry, stat statfsFn, timeout time.Duration) ([]Disk, []string) {
	var disks []Disk
	var warns []string
	for _, m := range mounts {
		sf, err := statfsWithTimeout(stat, m.Mount, timeout)
		if err != nil {
			// A mount path that is not there in this process's namespace (the unit has a private /tmp, a guest
			// path from another namespace) is not this scan's disk: skip it, do not call the snapshot partial.
			if !errors.Is(err, os.ErrNotExist) {
				warns = append(warns, "mount "+m.Mount+": "+err.Error())
			}
			continue
		}
		if sf.Blocks == 0 {
			continue
		}
		bs := int64(sf.Bsize)
		disks = append(disks, Disk{Mount: m.Mount, FS: m.FS, Size: int64(sf.Blocks) * bs,
			Free: int64(sf.Bavail) * bs, Used: (int64(sf.Blocks) - int64(sf.Bfree)) * bs,
			NoAtime: hasMountOpt(m.Opts, "noatime")})
	}
	return disks, warns
}

// RefreshDisks re-reads size, used and free of each disk with statfs and
// nothing else (no walk, no docker). A mount that fails keeps its old numbers.
func RefreshDisks(disks []Disk) ([]Disk, []string) {
	out := make([]Disk, len(disks))
	copy(out, disks)
	var warns []string
	for i, d := range out {
		sf, err := statfsWithTimeout(syscall.Statfs, d.Mount, statfsTimeout)
		if err != nil {
			warns = append(warns, "mount "+d.Mount+": "+err.Error())
			continue
		}
		if sf.Blocks == 0 {
			continue
		}
		bs := int64(sf.Bsize)
		out[i].Size, out[i].Free, out[i].Used = int64(sf.Blocks)*bs, int64(sf.Bavail)*bs, (int64(sf.Blocks)-int64(sf.Bfree))*bs
	}
	return out, warns
}
