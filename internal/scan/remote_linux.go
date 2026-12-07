package scan

import "os"

// readMounts is every mount in this process's namespace (nil when /proc is unreadable).
func readMounts() []mountEntry {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	defer f.Close()
	all, _ := parseMountinfo(f)
	return all
}
