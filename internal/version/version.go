// Package version holds the build's version, stamped by deploy/rollout.sh and
// the release build with -ldflags "-X github.com/your-moon/silo/internal/version.Version=...".
// A binary built by `go install ...@vX.Y.Z` has no stamp; it reports the module version Go recorded in it.
package version

import "runtime/debug"

// Version is `git describe --always --dirty` of the build, the module version for a `go install` build,
// "dev" for a plain go build.
var Version = "dev"

func init() {
	bi, ok := debug.ReadBuildInfo()
	Version = resolve(Version, bi, ok)
}

// resolve keeps a stamped version and otherwise falls back to the main module's version from the build info.
// A local build records "(devel)" (or nothing), which stays "dev".
func resolve(stamped string, bi *debug.BuildInfo, ok bool) string {
	if stamped != "dev" || !ok || bi == nil {
		return stamped
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return stamped
}
