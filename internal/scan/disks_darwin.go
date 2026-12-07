package scan

import (
	"fmt"
	"strings"
	"syscall"
)

func listDisks(tmpfs []string) ([]Disk, []string, error) {
	n, err := syscall.Getfsstat(nil, 2)
	if err != nil {
		return nil, nil, err
	}
	buf := make([]syscall.Statfs_t, n)
	if n, err = syscall.Getfsstat(buf, 2); err != nil {
		return nil, nil, err
	}
	var disks []Disk
	bySource := map[string]int{}
	// APFS volumes of one container (/, /System/Volumes/Data, /Volumes/Recovery) share one pool of blocks and
	// report the same numbers: they are one disk, so they are keyed by those numbers instead of their device.
	for _, sf := range buf[:n] {
		fs := cstr(sf.Fstypename[:])
		mnt := cstr(sf.Mntonname[:])
		src := cstr(sf.Mntfromname[:])
		if fs == "apfs" {
			src = fmt.Sprintf("apfs:%d:%d:%d", sf.Blocks, sf.Bfree, sf.Bavail)
		}
		if fs == "devfs" || fs == "autofs" || strings.HasPrefix(mnt, "/System/Volumes/") && mnt != "/System/Volumes/Data" {
			continue
		}
		bs := int64(sf.Bsize)
		d := Disk{Mount: mnt, FS: fs, Size: int64(sf.Blocks) * bs, Free: int64(sf.Bavail) * bs, Used: (int64(sf.Blocks) - int64(sf.Bfree)) * bs}
		if i, ok := bySource[src]; ok {
			if len(mnt) < len(disks[i].Mount) {
				disks[i] = d
			}
			continue
		}
		bySource[src] = len(disks)
		disks = append(disks, d)
	}
	return disks, nil, nil
}

func cstr(b []int8) string {
	var s []byte
	for _, c := range b {
		if c == 0 {
			break
		}
		s = append(s, byte(c))
	}
	return string(s)
}
