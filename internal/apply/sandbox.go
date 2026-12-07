package apply

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SandboxProblem is the line shown on the page and in the log for a clean root
// the apply unit cannot write.
func SandboxProblem(root string) string {
	return sandboxPrefix + root + sandboxSuffix + " re-run install.sh"
}

const (
	sandboxPrefix = "clean root "
	sandboxSuffix = " not in the sandbox:"
)

// ReadOnlyRoots returns the clean roots that sit on a read-only mount, judged
// by /proc/self/mountinfo text: the mount with the longest mount point that
// contains the root decides, and "ro" among its mount options (the unit's
// ProtectSystem=strict makes everything outside ReadWritePaths so) counts.
// A root that does not exist is left out: install.sh lists it with "-" and the
// plan cannot pick anything under it.
func ReadOnlyRoots(mountinfo io.Reader, roots []string, exists func(string) bool) []string {
	type mnt struct {
		point string
		ro    bool
	}
	var mounts []mnt
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		left, right, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		l, r := strings.Fields(left), strings.Fields(right)
		if len(l) < 6 || len(r) < 3 {
			continue
		}
		ro := hasOpt(l[5], "ro") || hasOpt(r[2], "ro")
		mounts = append(mounts, mnt{point: unescapeMount(l[4]), ro: ro})
	}
	var bad []string
	for _, root := range roots {
		if !exists(root) {
			continue
		}
		best := -1
		for i, m := range mounts {
			if within(root, m.point) && (best < 0 || len(m.point) >= len(mounts[best].point)) {
				best = i
			}
		}
		if best >= 0 && mounts[best].ro {
			bad = append(bad, root)
		}
	}
	sort.Strings(bad)
	return bad
}

// ReadOnlyCleanRoots checks the roots against this process's own mounts: run
// inside the apply unit it sees the unit's sandbox.
func ReadOnlyCleanRoots(roots []string) []string {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil // not Linux: no sandbox to check
	}
	defer f.Close()
	return ReadOnlyRoots(f, roots, func(p string) bool { _, err := os.Stat(p); return err == nil })
}

// MarkSandbox skips every directory action that sits under a root listed in
// badRoots, so apply never even tries to write there.
func MarkSandbox(actions []Action, badRoots []string) []Action {
	if len(badRoots) == 0 {
		return actions
	}
	out := make([]Action, len(actions))
	copy(out, actions)
	for i := range out {
		if out[i].Skip != "" || out[i].Item.Path == "" {
			continue
		}
		for _, r := range badRoots {
			if within(out[i].Item.Path, r) {
				out[i].Skip = SandboxProblem(r)
				break
			}
		}
	}
	return out
}

func within(path, root string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return path == root || root == "/" || strings.HasPrefix(path, root+"/")
}

func hasOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

func unescapeMount(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
