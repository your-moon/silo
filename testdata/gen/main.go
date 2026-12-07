// Command gen writes the small, invented fixtures in testdata/.
//
// Run it from the repository root:
//
//	go run ./testdata/gen
//
// Every value is made up: a seeded PRNG picks ids and sizes, images are generic (postgres, redis, nginx and a
// fictional acme registry), paths live under /srv/ci. The output is deterministic, so re-running it must leave
// `git status` clean. The shapes follow the Docker Engine API (GET /system/df, GET /containers/json?all=1),
// `docker system df -v --format json`, `docker buildx du --verbose` and /proc/self/mountinfo.
//
// Tests in internal/scan read the files and assert behaviour against the entities pinned below (pinned*).
package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// base is the instant the fixtures pretend to be captured at.
var base = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

var rng = rand.New(rand.NewPCG(20260115, 7))

func hexs(n int) string {
	const d = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = d[rng.IntN(16)]
	}
	return string(b)
}

func base36(n int) string {
	const d = "0123456789abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, n)
	for i := range b {
		b[i] = d[rng.IntN(len(d))]
	}
	return string(b)
}

func between(lo, hi int64) int64 { return lo + rng.Int64N(hi-lo+1) }

// Pinned entities the tests look up by name.
const (
	pinnedDBVolume    = "shop_dev_db_data"
	pinnedDBVolumeLen = 5662729987
	pinnedRunnerCache = "runner-0a1b2c3d4e5f60718293a4b5c6d7e8f9-cache-5f4e3d2c1b0a99887766554433221100"
	pinnedRunnerProj  = "101"
	pinnedRunnerID    = "r-ci-1"
	pinnedBuildID     = "k1ogzij5fl1avvzdk9w6ndyx8"
	pinnedBuildSize   = 45854720
	pinnedAPIImage    = "registry.example.com/acme/api:dev-1f2e3d4c"
)

type image struct {
	id, parent, repo, tag string
	size, shared          int64
	containers            int
	created               time.Time
	extraTag              string // a second tag on the same image
}

type container struct {
	id, name, image, imageID, state, status string
	created                                 time.Time
	volumes                                 []string
	binds                                   []string
	ports                                   [][2]int
}

type volume struct {
	name   string
	size   int64
	refs   int
	labels map[string]string
	at     time.Time
}

type build struct {
	id, parent, typ, desc string
	size                  int64
	inUse, shared         bool
	created, lastUsed     time.Time
	usage                 int
}

func main() {
	imgs := mkImages()
	conts := mkContainers(imgs)
	vols := mkVolumes()
	builds := mkBuilds()
	for i := range vols { // refcount follows the containers that mount the volume
		for _, c := range conts {
			for _, v := range c.volumes {
				if v == vols[i].name {
					vols[i].refs++
				}
			}
		}
	}
	for i := range imgs {
		imgs[i].containers = 0
		for _, c := range conts {
			if c.imageID == imgs[i].id {
				imgs[i].containers++
			}
		}
	}
	dir := "testdata"
	write(dir, "apidf.ci-1.json", apiDF(imgs, conts, vols, builds))
	write(dir, "apips.ci-1.json", apiPS(conts))
	write(dir, "sysdf.ci-1.json", cliDF(imgs, conts, vols, builds))
	write(dir, "buildx.ci-1.txt", buildx(builds))
	write(dir, "mountinfo.ci-1.txt", mountinfo())
}

func write(dir, name string, b []byte) {
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		panic(err)
	}
}

func mkImages() []image {
	mk := func(repo, tag string, size, shared int64, ageDays int) image {
		return image{id: "sha256:" + hexs(64), repo: repo, tag: tag, size: size, shared: shared,
			created: base.Add(-time.Duration(ageDays) * 24 * time.Hour)}
	}
	reg := "registry.example.com/acme/"
	imgs := []image{
		mk("postgres", "16", 436_000_000, 0, 30),
		mk("redis", "7", 117_000_000, 0, 40),
		mk("nginx", "1.27", 188_000_000, 0, 20),
		mk(reg+"api", "dev-1f2e3d4c", 440_000_000, 150_900_000, 1), // running
		mk(reg+"api", "dev-0a9b8c7d", 438_000_000, 150_900_000, 6), // stopped container
		mk(reg+"web", "prod-17", 92_400_000, 9_073_000, 12),        // unused
		mk(reg+"worker", "dev-5e6f7a8b", 301_000_000, 150_900_000, 3),
		mk("", "", 77_000_000, 0, 50), // dangling
		mk("", "", 41_000_000, 0, 60), // dangling
		mk("alpine", "3.20", 8_000_000, 0, 90),
	}
	imgs[4].parent = imgs[3].id // a layer chain, newest child last
	imgs[3].parent = imgs[6].id
	imgs[9].extraTag = "alpine:latest"
	return imgs
}

func mkContainers(imgs []image) []container {
	mk := func(name string, im int, state, status string, age time.Duration, vols []string, binds []string, ports [][2]int) container {
		img := imgs[im]
		ref := img.repo + ":" + img.tag
		return container{id: hexs(64), name: name, image: ref, imageID: img.id, state: state, status: status,
			created: base.Add(-age), volumes: vols, binds: binds, ports: ports}
	}
	return []container{
		mk("shop_dev_db", 0, "running", "Up 5 hours (healthy)", 5*time.Hour, []string{pinnedDBVolume}, nil, [][2]int{{5432, 15432}}),
		mk("shop_dev_cache", 1, "running", "Up 5 hours", 5*time.Hour, nil, nil, [][2]int{{6379, 16379}}),
		mk("shop_dev_proxy", 2, "running", "Up 5 hours", 5*time.Hour, nil, []string{"/srv/ci/stacks/shop/proxy"}, [][2]int{{80, 8080}}),
		mk("shop_dev_api", 3, "running", "Up 2 minutes", 2*time.Minute, nil, []string{"/srv/ci/stacks/shop/uploads"}, [][2]int{{8000, 8004}}),
		mk("shop_old_api", 4, "exited", "Exited (0) 6 days ago", 6*24*time.Hour, []string{"shop_old_data"}, nil, nil),
		mk("shop_dev_worker", 6, "running", "Up 3 days", 3*24*time.Hour, nil, nil, nil),
	}
}

func mkVolumes() []volume {
	var vs []volume
	vs = append(vs, volume{name: pinnedDBVolume, size: pinnedDBVolumeLen, at: base.Add(-30 * 24 * time.Hour)})
	vs = append(vs, volume{name: "shop_old_data", size: 812_000_000, at: base.Add(-40 * 24 * time.Hour)})
	projects := []string{pinnedRunnerProj, "102", "103", "104", "105"}
	for i, p := range projects {
		name := fmt.Sprintf("runner-%s-cache-%s", hexs(32), hexs(32))
		if i == 0 {
			name = pinnedRunnerCache
		}
		jobID := between(2000, 9000)
		vs = append(vs, volume{name: name, size: between(100_000_000, 2_500_000_000), at: base.Add(-time.Duration(between(1, 20)) * 24 * time.Hour),
			labels: map[string]string{
				"com.gitlab.gitlab-runner.destination":      "/cache",
				"com.gitlab.gitlab-runner.job.id":           fmt.Sprint(jobID),
				"com.gitlab.gitlab-runner.job.ref":          fmt.Sprintf("refs/merge-requests/%d/head", between(1, 60)),
				"com.gitlab.gitlab-runner.job.sha":          hexs(40),
				"com.gitlab.gitlab-runner.job.url":          fmt.Sprintf("https://gitlab.example.com/acme/proj-%02d/-/jobs/%d", i+1, jobID),
				"com.gitlab.gitlab-runner.managed":          "true",
				"com.gitlab.gitlab-runner.pipeline.id":      fmt.Sprint(between(1000, 4000)),
				"com.gitlab.gitlab-runner.project.id":       p,
				"com.gitlab.gitlab-runner.reusable":         "true",
				"com.gitlab.gitlab-runner.runner.id":        pinnedRunnerID,
				"com.gitlab.gitlab-runner.runner.local_id":  fmt.Sprint(i % 2),
				"com.gitlab.gitlab-runner.runner.system_id": "s_" + hexs(12),
				"com.gitlab.gitlab-runner.type":             "cache",
			}})
	}
	for i := 0; i < 4; i++ { // anonymous volumes nobody mounts
		vs = append(vs, volume{name: hexs(64), size: between(1_000, 90_000_000), at: base.Add(-time.Duration(between(2, 60)) * 24 * time.Hour)})
	}
	return vs
}

func mkBuilds() []build {
	descs := []string{"mount / from exec /bin/sh -c make build", "[build 3/6] COPY . .", "[deps 2/3] RUN go mod download",
		"local source for context", "", "[final 4/4] RUN adduser app", "pulled from docker.io/library/alpine:3.20"}
	var bs []build
	for i := 0; i < 12; i++ {
		created := base.Add(-time.Duration(between(1, 20)) * 24 * time.Hour)
		b := build{id: base36(25), typ: "regular", desc: descs[i%len(descs)], size: between(130, 80_000_000),
			shared: rng.IntN(3) == 0, created: created, usage: 1 + rng.IntN(3)}
		b.lastUsed = created.Add(time.Duration(between(1, 3000)) * time.Second)
		if i > 0 && i%5 == 0 { // never reused
			b.usage = 0
		}
		if i > 0 {
			b.parent = bs[i-1].id
		}
		bs = append(bs, b)
	}
	bs[0].id, bs[0].size, bs[0].shared, bs[0].usage = pinnedBuildID, pinnedBuildSize, true, 1
	bs[0].created = time.Date(2026, 1, 3, 4, 33, 19, 784059831, time.UTC)
	bs[0].lastUsed = time.Date(2026, 1, 3, 4, 35, 38, 837422381, time.UTC)
	return bs
}

func j(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

type m = map[string]any

func tags(im image) []string {
	if im.repo == "" {
		return []string{}
	}
	t := []string{im.repo + ":" + im.tag}
	if im.extraTag != "" {
		t = append(t, im.extraTag)
	}
	return t
}

func apiDF(imgs []image, conts []container, vols []volume, builds []build) []byte {
	var is, vs, bs []m
	for _, im := range imgs {
		digs := []string{}
		if im.repo != "" {
			digs = append(digs, im.repo+"@"+im.id)
		}
		is = append(is, m{"Containers": im.containers, "Created": im.created.Unix(), "Id": im.id, "Labels": m{}, "ParentId": im.parent,
			"RepoDigests": digs, "RepoTags": tags(im), "SharedSize": im.shared, "Size": im.size})
	}
	for _, v := range vols {
		lb := v.labels
		if lb == nil {
			lb = map[string]string{}
		}
		vs = append(vs, m{"CreatedAt": v.at.Format(time.RFC3339), "Driver": "local", "Labels": lb,
			"Mountpoint": "/var/lib/docker/volumes/" + v.name + "/_data", "Name": v.name, "Scope": "local",
			"UsageData": m{"RefCount": v.refs, "Size": v.size}})
	}
	for _, b := range builds {
		o := m{"ID": b.id, "Type": b.typ, "Description": b.desc, "InUse": b.inUse, "Shared": b.shared, "Size": b.size,
			"CreatedAt": b.created.Format(time.RFC3339Nano), "LastUsedAt": b.lastUsed.Format(time.RFC3339Nano), "UsageCount": b.usage}
		if b.parent != "" {
			o["Parents"] = []string{b.parent}
		}
		if b.usage == 0 {
			o["LastUsedAt"] = nil
		}
		bs = append(bs, o)
	}
	var total int64
	for _, im := range imgs {
		total += im.size
	}
	return j(m{"LayersSize": total, "Images": is, "Containers": []m{}, "Volumes": vs, "BuildCache": bs})
}

func apiPS(conts []container) []byte {
	out := []m{}
	for _, c := range conts {
		ports := []m{}
		for _, p := range c.ports {
			for _, ip := range []string{"0.0.0.0", "::"} {
				ports = append(ports, m{"IP": ip, "PrivatePort": p[0], "PublicPort": p[1], "Type": "tcp"})
			}
		}
		mounts := []m{}
		for _, v := range c.volumes {
			mounts = append(mounts, m{"Type": "volume", "Name": v, "Source": "/var/lib/docker/volumes/" + v + "/_data", "Destination": "/data", "RW": true})
		}
		for _, b := range c.binds {
			mounts = append(mounts, m{"Type": "bind", "Source": b, "Destination": "/mnt/" + filepath.Base(b), "RW": true})
		}
		out = append(out, m{"Id": c.id, "Names": []string{"/" + c.name}, "Image": c.image, "ImageID": c.imageID, "Created": c.created.Unix(),
			"Ports": ports, "Labels": m{}, "State": c.state, "Status": c.status, "Mounts": mounts})
	}
	return j(out)
}

func human(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.4gGB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.4gMB", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.3gkB", float64(n)/1e3)
	}
	return fmt.Sprintf("%dB", n)
}

func goTime(t time.Time) string { return t.Format("2006-01-02 15:04:05.999999999 -0700 MST") }

func cliDF(imgs []image, conts []container, vols []volume, builds []build) []byte {
	var is, cs, vs, bs []m
	for _, im := range imgs {
		repo, tag := im.repo, im.tag
		if repo == "" {
			repo, tag = "<none>", "<none>"
		}
		is = append(is, m{"Containers": fmt.Sprint(im.containers), "CreatedAt": im.created.Format("2006-01-02 15:04:05 -0700 MST"),
			"Digest": "", "ID": im.id, "Repository": repo, "SharedSize": human(im.shared), "Size": human(im.size),
			"Tag": tag, "UniqueSize": human(im.size - im.shared)})
		if im.extraTag != "" {
			r, t, _ := strings.Cut(im.extraTag, ":")
			is = append(is, m{"Containers": fmt.Sprint(im.containers), "CreatedAt": im.created.Format("2006-01-02 15:04:05 -0700 MST"),
				"Digest": "", "ID": im.id, "Repository": r, "SharedSize": human(im.shared), "Size": human(im.size),
				"Tag": t, "UniqueSize": human(im.size - im.shared)})
		}
	}
	for _, c := range conts {
		cs = append(cs, m{"Command": "\"/entrypoint.sh\"", "CreatedAt": c.created.Format("2006-01-02 15:04:05 -0700 MST"), "ID": c.id,
			"Image": c.image, "Labels": "", "LocalVolumes": fmt.Sprint(len(c.volumes)), "Mounts": strings.Join(c.volumes, ","),
			"Names": c.name, "State": c.state, "Status": c.status})
	}
	for _, v := range vols {
		var lb []string
		for _, k := range sortedKeys(v.labels) {
			lb = append(lb, k+"="+v.labels[k])
		}
		vs = append(vs, m{"Driver": "local", "Labels": strings.Join(lb, ","), "Links": fmt.Sprint(v.refs),
			"Mountpoint": "/var/lib/docker/volumes/" + v.name + "/_data", "Name": v.name, "Scope": "local", "Size": human(v.size)})
	}
	for _, b := range builds {
		lu := goTime(b.lastUsed)
		if b.usage == 0 {
			lu = ""
		}
		bs = append(bs, m{"CacheType": b.typ, "CreatedAt": goTime(b.created), "Description": b.desc, "ID": b.id, "InUse": fmt.Sprint(b.inUse),
			"LastUsedAt": lu, "Parent": b.parent, "Shared": fmt.Sprint(b.shared), "Size": human(b.size), "UsageCount": fmt.Sprint(b.usage)})
	}
	return j(m{"Images": is, "Containers": cs, "Volumes": vs, "BuildCache": bs})
}

func sortedKeys(mm map[string]string) []string {
	var ks []string
	for k := range mm {
		ks = append(ks, k)
	}
	for i := range ks {
		for k := i + 1; k < len(ks); k++ {
			if ks[k] < ks[i] {
				ks[i], ks[k] = ks[k], ks[i]
			}
		}
	}
	return ks
}

// buildx writes `docker buildx du --verbose`. "Last used" is relative to the capture time, as the CLI prints it.
func buildx(builds []build) []byte {
	var sb strings.Builder
	for i, b := range builds {
		if i > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "ID:           %s\n", b.id)
		sb.WriteString("Parents:\n")
		if b.parent != "" {
			fmt.Fprintf(&sb, " - %s\n", b.parent)
		}
		fmt.Fprintf(&sb, "Created at:   %s\n", goTime(b.created))
		sb.WriteString("Mutable:      false\n")
		sb.WriteString("Reclaimable:  true\n")
		fmt.Fprintf(&sb, "Shared:       %v\n", b.shared)
		fmt.Fprintf(&sb, "Size:         %s\n", human(b.size))
		fmt.Fprintf(&sb, "Usage count:  %d\n", b.usage)
		fmt.Fprintf(&sb, "Last used:    %d days ago\n", int(base.Sub(b.lastUsed).Hours()/24))
		sb.WriteString("Type:         " + b.typ + "\n")
	}
	return []byte(sb.String())
}

// mountinfo writes a /proc/self/mountinfo with pseudo mounts, the root disk, a boot disk, one data disk with a
// bind mount of itself, a bind mount of the root disk, a tmpfs, and docker overlay mounts.
func mountinfo() []byte {
	lines := []string{
		"24 30 0:22 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw",
		"25 30 0:23 / /proc rw,nosuid,nodev,noexec,relatime shared:13 - proc proc rw",
		"26 30 0:5 / /dev rw,nosuid,relatime shared:2 - devtmpfs udev rw,size=8145174k,mode=755",
		"27 26 0:24 / /dev/pts rw,nosuid,noexec,relatime shared:3 - devpts devpts rw,gid=5,mode=620,ptmxmode=000",
		"28 30 0:25 / /run rw,nosuid,nodev,noexec,relatime shared:5 - tmpfs tmpfs rw,size=1629036k,mode=755",
		"30 1 252:0 / / rw,relatime shared:1 - ext4 /dev/mapper/vg0-root rw",
		"32 26 0:27 / /dev/shm rw,nosuid,nodev shared:4 - tmpfs tmpfs rw",
		"34 24 0:29 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:10 - cgroup2 cgroup2 rw,nsdelegate",
		"45 30 8:2 / /boot rw,relatime shared:30 - ext4 /dev/sda2 rw",
		"47 45 8:1 / /boot/efi rw,relatime shared:46 - vfat /dev/sda1 rw,fmask=0022,dmask=0022,errors=remount-ro",
		"50 30 8:17 / /srv/ci/data rw,noatime shared:48 - ext4 /dev/sdb1 rw",
		"51 30 8:17 /ws /srv/ci/data/ws rw,noatime shared:48 - ext4 /dev/sdb1 rw",
		"52 30 252:0 /cache /tmp/ci-cache rw,relatime shared:1 - ext4 /dev/mapper/vg0-root rw",
		"53 28 0:36 / /run/lock rw,nosuid,nodev,noexec,relatime shared:50 - tmpfs tmpfs rw,size=5120k",
		"54 25 0:37 / /proc/sys/fs/binfmt_misc rw,nosuid,nodev,noexec,relatime shared:52 - binfmt_misc binfmt_misc rw",
	}
	for i := 0; i < 6; i++ {
		id := hexs(64)
		lines = append(lines, fmt.Sprintf("%d 30 0:%d / /var/lib/docker/rootfs/overlayfs/%s rw,relatime shared:%d - overlay overlay rw,lowerdir=/var/lib/docker/overlay2/l/%s",
			100+i, 60+i, id, 100+i, strings.ToUpper(hexs(26))))
		lines = append(lines, fmt.Sprintf("%d 28 0:4 net:[%d] /run/docker/netns/%s rw shared:%d - nsfs nsfs rw",
			200+i, 4026532000+i*60, hexs(12), 300+i))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
