package scan

import (
	"os"
	"syscall"
)

func listDisks(tmpfs []string) ([]Disk, []string, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	all, err := parseMountinfo(f)
	if err != nil {
		return nil, nil, err
	}
	d, w := disksFromMounts(selectMounts(all, tmpfs), syscall.Statfs, statfsTimeout)
	return d, w, nil
}
