package scan

import (
	"os"
	"time"
)

// UsedAt is when a regular file was last used: the later of its mtime and its
// atime. Read-mostly caches (cargo registry, npm, a node runtime) are only read
// by builds, so their mtime says "idle" while they are hot; with relatime the
// kernel moves atime forward on the first read of each day. Silo itself only
// lstats files, so it never touches atime. On a noatime mount atime is older
// than mtime and this is plain mtime. Directories use mtime only: listing a
// directory (our own walk included) moves its atime.
func UsedAt(fi os.FileInfo) time.Time {
	t := fi.ModTime()
	if !fi.Mode().IsRegular() {
		return t
	}
	if a := atime(fi); a.After(t) {
		return a
	}
	return t
}
