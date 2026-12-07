package scan

import (
	"io"
	"regexp"
	"strings"
)

// Exclusions follow prometheus/node_exporter's filesystem collector.
var (
	excludeFS = regexp.MustCompile(`^(autofs|binfmt_misc|bpf|cgroup2?|configfs|debugfs|devpts|devtmpfs|fusectl|hugetlbfs|iso9660|mqueue|nsfs|overlay|proc|procfs|pstore|rpc_pipefs|securityfs|selinuxfs|squashfs|erofs|sysfs|tracefs|ramfs)$`)
	// Only local block filesystems are this host's disks: network, shared-folder and fuse mounts are another
	// machine's disk (a virtiofs share of the backing host's cache is counted there, not here).
	excludeRemoteFS = regexp.MustCompile(`^(virtiofs|9p|fuse|fuse\..+|nfs\d*|cifs|smb3|smbfs|ceph|glusterfs|afs|lustre|beegfs|vboxsf|vmhgfs|davfs|sshfs)$`)
	excludeMount    = regexp.MustCompile(`^/(dev|proc|sys|run/credentials/.+|var/lib/docker/.+|var/lib/containers/storage/.+)($|/)`)
)

type mountEntry struct {
	Dev, Mount, FS, Source string
	Opts                   string // mount options and super options, comma separated
}

// parseMountinfo reads /proc/self/mountinfo.
func parseMountinfo(r io.Reader) ([]mountEntry, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var out []mountEntry
	for _, line := range strings.Split(string(b), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		l, rt := strings.Fields(left), strings.Fields(right)
		if len(l) < 5 || len(rt) < 2 {
			continue
		}
		opts := ""
		if len(l) > 5 {
			opts = l[5]
		}
		if len(rt) > 2 {
			opts += "," + rt[2]
		}
		out = append(out, mountEntry{Dev: l[2], Mount: unescape(l[4]), FS: rt[0], Source: rt[1], Opts: opts})
	}
	return out, nil
}

// selectMounts drops pseudo filesystems and keeps one mount per device
// (the shortest path), so bind mounts of the same disk appear once.
func selectMounts(all []mountEntry, tmpfs []string) []mountEntry {
	want := map[string]bool{}
	for _, m := range tmpfs {
		want[m] = true
	}
	var out []mountEntry
	byDev := map[string]int{}
	for _, m := range all {
		if excludeFS.MatchString(m.FS) || excludeRemoteFS.MatchString(m.FS) || excludeMount.MatchString(m.Mount) || (m.FS == "tmpfs" && !want[m.Mount]) {
			continue
		}
		if i, ok := byDev[m.Dev]; ok {
			if len(m.Mount) < len(out[i].Mount) {
				out[i] = m
			}
			continue
		}
		byDev[m.Dev] = len(out)
		out = append(out, m)
	}
	return out
}

func unescape(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// hasMountOpt reports whether the comma separated options include opt.
func hasMountOpt(opts, opt string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == opt {
			return true
		}
	}
	return false
}
