package scan

import (
	"path/filepath"
	"strings"
)

// remoteMounts keeps the mounts that hold another machine's disk: shared folders and network or fuse
// file systems. listDisks leaves them out; a cache directory on one is flagged so it is not counted twice.
func remoteMounts(all []mountEntry) []mountEntry {
	var out []mountEntry
	for _, m := range all {
		if excludeRemoteFS.MatchString(m.FS) {
			out = append(out, m)
		}
	}
	return out
}

// remoteFS returns the file system type of the remote mount that holds path ("" when it is on a local disk).
// The longest mount wins over a local mount only if it is the longest of all mounts, so a local bind mount
// laid over a remote one is not flagged.
func remoteFS(all []mountEntry, path string) string {
	path = filepath.Clean(path)
	best, fs := -1, ""
	for _, m := range all {
		mp := filepath.Clean(m.Mount)
		if path != mp && !strings.HasPrefix(path, strings.TrimSuffix(mp, "/")+"/") {
			continue
		}
		if len(mp) >= best {
			best = len(mp)
			fs = ""
			if excludeRemoteFS.MatchString(m.FS) {
				fs = m.FS
			}
		}
	}
	return fs
}
