package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/units"
)

type dfImage struct {
	Containers, CreatedAt, ID, Repository, Tag, Size, UniqueSize string
}
type dfContainer struct {
	ID, Image, Names, State, Mounts, CreatedAt string
}
type dfVolume struct {
	Name, Size, Links, Labels, Mountpoint string
}
type dfBuild struct {
	CacheType, CreatedAt, ID, InUse, LastUsedAt, Shared, Size, UsageCount, Description string
}
type systemDF struct {
	Images     []dfImage
	Containers []dfContainer
	Volumes    []dfVolume
	BuildCache []dfBuild
}

func parseTime(s string) time.Time {
	for _, l := range []string{"2006-01-02 15:04:05.999999999 -0700 MST", "2006-01-02 15:04:05 -0700 MST"} {
		if t, err := time.Parse(l, s); err == nil && t.Year() > 1 {
			return t
		}
	}
	return time.Time{}
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

// ParseSystemDF turns the output of `docker system df -v --format json`
// into items. Mount and Owner are filled in later by Scan.
func ParseSystemDF(data []byte) ([]Item, error) {
	var df systemDF
	if err := json.Unmarshal(data, &df); err != nil {
		return nil, fmt.Errorf("docker system df json: %w", err)
	}
	// image id / volume name -> state of the containers using them
	type use struct {
		running, stopped bool
		last             time.Time
	}
	imgUse, volUse := map[string]*use{}, map[string]*use{}
	mark := func(m map[string]*use, k string, running bool, created time.Time) {
		u := m[k]
		if u == nil {
			u = &use{}
			m[k] = u
		}
		if running {
			u.running = true
		} else {
			u.stopped = true
		}
		if created.After(u.last) {
			u.last = created
		}
	}
	for _, c := range df.Containers {
		running := c.State == "running" || c.State == "restarting" || c.State == "paused"
		created := parseTime(c.CreatedAt)
		mark(imgUse, c.Image, running, created)
		for _, m := range strings.Split(c.Mounts, ",") {
			if m != "" {
				mark(volUse, m, running, created)
			}
		}
	}

	var items []Item
	seenImg := map[string]bool{}
	for _, im := range df.Images {
		ref := im.ID
		name := im.Repository + ":" + im.Tag
		dangling := im.Repository == "<none>"
		if !dangling {
			ref = name
		} else {
			name = "<untagged> " + shortID(im.ID)
		}
		size, err := units.Parse(firstNonEmpty(im.UniqueSize, im.Size))
		if err != nil {
			size, _ = units.Parse(im.Size)
		}
		if seenImg[im.ID] { // extra tag of the same image frees nothing on its own
			size = 0
		}
		seenImg[im.ID] = true
		it := Item{
			ID: "image:" + ref + "@" + shortID(im.ID), Name: name, Kind: KindImage,
			Size: size, Dangling: dangling, Ref: ref, ImageID: im.ID, Approx: true,
		}
		if atoi(im.Containers) > 0 {
			it.InUse = true
		}
		var matched, running bool
		for _, k := range []string{im.ID, shortID(im.ID), name} {
			if u := imgUse[k]; u != nil {
				matched = true
				running = running || u.running
				if u.last.After(it.LastUsed) {
					it.LastUsed, it.LastUsedSrc = u.last, "container"
				}
			}
		}
		if matched {
			it.InUse = true
			it.Stopped = !running
		}
		items = append(items, it)
	}
	for _, v := range df.Volumes {
		size, _ := units.Parse(v.Size)
		it := Item{
			ID: "volume:" + v.Name, Name: v.Name, Kind: KindVolume, Size: size,
			Dangling: atoi(v.Links) == 0, InUse: atoi(v.Links) > 0, Ref: v.Name, Path: v.Mountpoint, Approx: true,
		}
		if u := volUse[v.Name]; u != nil {
			it.Stopped = !u.running && u.stopped
			it.LastUsed, it.LastUsedSrc = u.last, "container"
		}
		if m := labelValue(v.Labels, "com.gitlab.gitlab-runner.project.id"); m != "" {
			it.Labels = "project.id=" + m
		}
		items = append(items, it)
	}
	for _, b := range df.BuildCache {
		size, _ := units.Parse(b.Size)
		n := atoi(b.UsageCount)
		items = append(items, Item{
			ID: "buildcache:" + b.ID, Name: buildName(b.ID, b.Description, b.CacheType), Kind: KindBuildCache,
			Size: size, LastUsed: parseTime(b.LastUsedAt), LastUsedSrc: "buildkit", UsageCount: n, Shared: b.Shared == "true",
			InUse: b.InUse == "true", Dangling: n == 0, Ref: b.ID, Approx: true,
		})
	}
	return items, nil
}

func buildName(id, desc, typ string) string {
	d := strings.TrimSpace(desc)
	if len(d) > 60 {
		d = d[:60]
	}
	if d == "" {
		d = typ
	}
	return shortID(id) + " " + d
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" && s != "N/A" {
			return s
		}
	}
	return ""
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func labelValue(labels, key string) string {
	for _, kv := range strings.Split(labels, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

var (
	reAgo = regexp.MustCompile(`(?i)^(?:about |less than )?(an?|\d+) (second|minute|hour|day|week|month|year)s? ago$`)
	dur   = map[string]time.Duration{
		"second": time.Second, "minute": time.Minute, "hour": time.Hour,
		"day": 24 * time.Hour, "week": 7 * 24 * time.Hour, "month": 30 * 24 * time.Hour, "year": 365 * 24 * time.Hour,
	}
)

func parseAgo(s string, now time.Time) time.Time {
	m := reAgo.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return time.Time{}
	}
	n := 1
	if m[1] != "a" && m[1] != "an" {
		n, _ = strconv.Atoi(m[1])
	}
	return now.Add(-time.Duration(n) * dur[strings.ToLower(m[2])])
}

// ParseBuildxDU parses `docker buildx du --builder NAME --verbose`.
// "Last used" is printed relative ("4 days ago"), so times are approximate.
func ParseBuildxDU(data []byte, builder string, now time.Time) []Item {
	var items []Item
	for _, block := range strings.Split(string(data), "\n\n") {
		f := map[string]string{}
		for _, line := range strings.Split(block, "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, " ") {
				f[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		id := f["ID"]
		if id == "" {
			continue
		}
		size, _ := units.Parse(f["Size"])
		n := atoi(f["Usage count"])
		lu := parseAgo(f["Last used"], now)
		items = append(items, Item{
			ID: "buildcache:" + builder + ":" + id, Name: shortID(id) + " " + f["Type"], Kind: KindBuildCache,
			Size: size, LastUsed: lu, LastUsedSrc: "buildkit", UsageCount: n, Shared: f["Shared"] == "true", Dangling: n == 0, Approx: true,
			Ref: id, Builder: builder,
		})
	}
	return items
}

func collectDockerCLI(ctx context.Context, r Runner, cmd []string, builders []string, now time.Time) (items []Item, root string, warns []string) {
	run := func(args ...string) ([]byte, error) {
		return r.Run(ctx, cmd[0], append(append([]string{}, cmd[1:]...), args...)...)
	}
	b, err := run("info", "--format", "{{.DockerRootDir}}")
	if err != nil {
		return nil, "", []string{"docker: " + err.Error()}
	}
	root = strings.TrimSpace(string(b))
	b, err = run("system", "df", "-v", "--format", "json")
	if err != nil {
		return nil, root, []string{"docker: " + err.Error()}
	}
	items, err = ParseSystemDF(b)
	if err != nil {
		return nil, root, []string{err.Error()}
	}
	for _, name := range builders {
		out, err := run("buildx", "du", "--builder", name, "--verbose")
		if err != nil {
			warns = append(warns, "buildx "+name+": "+err.Error())
			continue
		}
		for _, it := range ParseBuildxDU(out, name, now) {
			items = append(items, it)
		}
	}
	return items, root, warns
}
