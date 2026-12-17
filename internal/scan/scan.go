package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/gradlehome"
)

type Options struct {
	Config  *config.Config
	Runner  Runner
	Now     time.Time
	History []*Snapshot // earlier snapshots, oldest first
	Socket  string      // docker socket; default from DOCKER_HOST or /var/run/docker.sock

	Walker        func(ctx context.Context, path string, workers int, evict string, now time.Time) (DirStat, error) // default WalkDirCtx; tests fake it
	PressureEvery time.Duration                                                                                     // re-read pressure during a walk; default 10s
	Pressure      func() (float64, bool)                                                                            // "full avg10" of /proc/pressure/io; default reads the file
	OwnPSI        func() (float64, bool)                                                                            // what the snapshot records as io_full_avg10; default reads the file
	Mounts        []mountEntry                                                                                      // tests: the mount table instead of this process's
	OnlyDirs      map[string]bool                                                                                   // non-nil: re-check mode (apply). Measure only these directory paths, each one due now, under the usual pressure and budget limits
}

var reProject = regexp.MustCompile(`project-(\d+)`)

func Run(ctx context.Context, o Options) (*Snapshot, error) {
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.Config == nil {
		o.Config = config.Default()
	}
	if o.Runner == nil {
		o.Runner = ExecRunner{}
	}
	host, _ := os.Hostname()
	snap := &Snapshot{SchemaVersion: SchemaVersion, Time: o.Now.UTC(), Host: host}
	readPSI := o.OwnPSI // this machine's own pressure; Pressure may be raised by the backing host's
	if readPSI == nil {
		readPSI = IOPressure
	}
	if v, ok := readPSI(); ok { // before our own walks add to it
		snap.IOFull = &v
	}
	disks, dw, err := listDisks(o.Config.TmpfsMounts)
	if err != nil {
		return nil, err
	}
	snap.Disks = disks
	if len(dw) > 0 {
		snap.Warns, snap.Partial = append(snap.Warns, dw...), true
	}
	sort.Slice(snap.Disks, func(i, j int) bool { return snap.Disks[i].Mount < snap.Disks[j].Mount })
	for i := range snap.Disks {
		snap.Disks[i].Burst = diskBurst(snap.Disks[i], o.History, o.Now)
	}

	items := collectDirs(ctx, o, snap)
	var root string
	var binds []string
	if o.Config.DockerEnabled() {
		var dockerItems []Item
		var w []string
		dockerItems, root, binds, w = collectDocker(ctx, o, snap)
		snap.Warns = append(snap.Warns, w...)
		items = append(items, dockerItems...)
	}
	if mounts := o.Mounts; mounts == nil {
		markRemote(items, readMounts())
	} else {
		markRemote(items, mounts)
	}
	ApplyHistory(items, o.History, o.Now)
	InheritFromChildren(items)
	for i := range items {
		it := &items[i]
		switch {
		case it.Kind == KindDir:
			it.Mount = MountFor(snap.Disks, it.Path)
		case it.Builder != "":
			if m := o.Config.BuilderMounts[it.Builder]; m != "" {
				it.Mount = MountFor(snap.Disks, m)
			} else {
				it.Mount = MountFor(snap.Disks, root)
			}
		default:
			it.Mount = MountFor(snap.Disks, root)
		}
		assignOwner(o.Config, it)
		if it.Kind == KindDir {
			markBound(it, binds)
			if d := snap.Disk(it.Mount); d != nil && d.NoAtime && it.Evict == "" {
				it.NoAtime = true
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.Kind == KindDir {
			if svc, ok := o.Config.ServiceAt(it.Path); ok && svc.Host == host {
				it.Service, it.Owner = svc.Name, config.ServiceOwner
			}
		}
	}
	snap.Items = items
	snap.Hardware, snap.Warns = collectHardware(o.Config, snap.Disks, snap.Warns)
	return snap, nil
}

// markRemote flags directory items that live on a shared or network mount (a virtiofs share of the backing
// host's cache): the bytes belong to another host's disk, which already counts them.
func markRemote(items []Item, all []mountEntry) {
	if len(remoteMounts(all)) == 0 {
		return
	}
	for i := range items {
		if items[i].Kind == KindDir {
			items[i].Remote = remoteFS(all, items[i].Path)
		}
	}
}

// markBound flags a directory that a running container has bind-mounted (the source is the directory, below it,
// or a directory that holds it): it is in use now, whatever its mtime says. A source too shallow to name a
// cache ("/", "/var") says nothing about a directory inside it.
func markBound(it *Item, binds []string) {
	for _, b := range binds {
		b = filepath.Clean(b)
		if b == it.Path || strings.HasPrefix(b, it.Path+"/") || (strings.Count(b, "/") >= 3 && strings.HasPrefix(it.Path, b+"/")) {
			it.InUse, it.Stopped = true, false
			return
		}
	}
}

// MountFor returns the mount point holding path (longest prefix), or "".
func MountFor(disks []Disk, path string) string {
	best := ""
	for _, d := range disks {
		m := strings.TrimSuffix(d.Mount, "/")
		if path == d.Mount || strings.HasPrefix(path, m+"/") || d.Mount == "/" {
			if len(d.Mount) > len(best) {
				best = d.Mount
			}
		}
	}
	if path == "" {
		return ""
	}
	return best
}

func assignOwner(c *config.Config, it *Item) {
	if it.Owner != "" {
		return
	}
	name := it.Name
	if it.Kind == KindImage {
		name = it.Ref
	}
	if o, ok := c.OwnerFor(it.Kind, it.Path, name, it.Labels); ok {
		it.Owner = o
		return
	}
	if it.Kind == KindImage {
		for _, ref := range append([]string{it.Ref}, it.Tags...) {
			if proj, ok := RegistryProject(c.Registries(), ref); ok {
				it.Owner = proj
				return
			}
		}
	}
	if strings.HasPrefix(it.Labels, "project.id=") {
		it.Owner = projectOwner(c, strings.TrimPrefix(it.Labels, "project.id="))
		return
	}
	if m := reProject.FindStringSubmatch(it.Name); m != nil {
		it.Owner = projectOwner(c, m[1])
		return
	}
	it.Owner = OwnerUnknown
}

// ProjectID returns the GitLab project id an item carries in its runner
// label or volume name, or "".
func ProjectID(it Item) string {
	if id, ok := strings.CutPrefix(it.Labels, "project.id="); ok {
		return id
	}
	if m := reProject.FindStringSubmatch(it.Name); m != nil {
		return m[1]
	}
	return ""
}

// RegistryProject maps an image under a team registry host to its GitLab
// project path: registry.example.com/group/proj/app:tag -> group/proj/app.
func RegistryProject(hosts []string, ref string) (string, bool) {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	for _, h := range hosts {
		rest, ok := strings.CutPrefix(ref, h+"/")
		if !ok {
			continue
		}
		if i := strings.LastIndexByte(rest, ':'); i > strings.LastIndexByte(rest, '/') {
			rest = rest[:i]
		}
		if rest != "" {
			return rest, true
		}
	}
	return "", false
}

func projectOwner(c *config.Config, id string) string {
	if n := c.Projects[id]; n != "" {
		return n
	}
	return "project-" + id
}

// collectDocker prefers the Engine API (exact bytes) and falls back to the
// CLI, whose sizes are rounded to 3 significant digits, when the socket is
// not readable or a custom docker_command is configured.
func collectDocker(ctx context.Context, o Options, snap *Snapshot) (items []Item, root string, binds []string, warns []string) {
	cmd := o.Config.DockerCmd()
	if len(cmd) == 1 && cmd[0] == "docker" {
		sock := o.Socket
		if sock == "" {
			sock = SocketPath()
		}
		it, r, bs, err := collectDockerAPI(ctx, sock, o.Now)
		if err == nil {
			for _, name := range o.Config.BuildxBuilders {
				warns = append(warns, "buildx_builders ignored over the API: BuildKit records of the default builder are already exact; "+name+" needs the CLI")
			}
			return it, r, bs, warns
		}
		warns = append(warns, "docker api unavailable ("+err.Error()+"), using the docker CLI: sizes are approximate (3 digits) and bind mounts of running containers are not read")
	}
	it, r, w := collectDockerCLI(ctx, o.Runner, cmd, o.Config.BuildxBuilders, o.Now)
	if len(w) > 0 {
		snap.Partial = true
	}
	return it, r, nil, append(warns, w...)
}

func collectDirs(ctx context.Context, o Options, snap *Snapshot) []Item {
	c := o.Config
	type job struct {
		cache config.Cache
		path  string
	}
	var jobs []job
	for _, ch := range append(append([]config.Cache(nil), c.Caches...), c.ServiceCaches(snap.Host)...) {
		matches := []string{ch.Path}
		glob := strings.ContainsAny(ch.Path, "*?[")
		if glob {
			m, err := filepath.Glob(ch.Path)
			if err != nil {
				snap.Warns = append(snap.Warns, "glob "+ch.Path+": "+err.Error())
				continue
			}
			matches = m
		}
		for _, p := range matches {
			if ch.Excludes(p) {
				continue
			}
			// A glob names cache directories; a plain file or symlink beside them is not one, and apply could
			// only fail on it ("not a plain directory"). A literal path may still name a file (a guest disk).
			if fi, err := os.Lstat(p); glob && err == nil && !fi.IsDir() {
				continue
			}
			if c := o.OnlyDirs; c != nil && !c[p] {
				continue
			}
			jobs = append(jobs, job{ch, p})
		}
	}
	pressure := o.Pressure
	if pressure == nil {
		pressure = IOPressure
	}
	walker := o.Walker
	if walker == nil {
		walker = WalkDirCtx
	}
	pressEvery := o.PressureEvery
	if pressEvery <= 0 {
		pressEvery = 10 * time.Second
	}
	// One walk at a time: walk_workers is the whole thread budget for the disk.
	start := time.Now()
	var items []Item
	for _, j := range jobs {
		name := j.cache.Name
		if name == "" || strings.ContainsAny(j.cache.Path, "*?[") {
			name = filepath.Base(j.path)
			if j.cache.Name != "" {
				name = j.cache.Name + "/" + name
			}
		}
		kind := j.cache.Kind
		if kind == "" {
			kind = "job-cache"
		}
		id := "dir:" + j.path
		identity := j.cache.Identity
		if identity == "" {
			identity = j.cache.Name
		}
		if identity == "" || strings.ContainsAny(j.cache.Path, "*?[") {
			base := filepath.Base(j.path)
			if identity != "" {
				identity += "/" + base
			} else {
				identity = base
			}
		}
		if _, err := os.Lstat(j.path); errors.Is(err, os.ErrNotExist) {
			continue // gone since an earlier scan (or never here): not an item, and no size is carried over
		}
		evict := j.cache.EvictFor(j.path)
		if evict == config.EvictWhole {
			evict = ""
		}
		if evict == config.EvictGradle && !gradlehome.Is(j.path) {
			snap.Warns = append(snap.Warns, "dir "+j.path+": evict: gradle but it has no caches/ or wrapper/dists/; evicted whole")
			evict = ""
		}
		prev, measured, hasPrev := lastMeasured(o.History, id)
		every := j.cache.EveryDur
		if o.OnlyDirs != nil {
			every = 0 // a re-check always wants a fresh size
		}
		in := DecideInput{Now: o.Now, Every: every, HasPrev: hasPrev, PrevMeasure: measured,
			Pressure: -1, MaxPressure: c.IOPressureLimit(), BudgetSpent: time.Since(start) >= c.WalkBudgetDur()}
		d := Decide(in)
		if d.Action == Walk { // a walk is due: look at the disk before starting it
			if p, ok := pressure(); ok {
				in.Pressure = p
				d = Decide(in)
			}
		}
		switch d.Action {
		case NotMeasured:
			items = append(items, Item{ID: id, Name: name, Kind: KindDir, Sub: kind, Owner: j.cache.Owner, Path: j.path,
				Unmeasured: true, StaleReason: d.Reason, Identity: identity})
			snap.Warns = append(snap.Warns, "dir "+j.path+": "+d.Reason)
			continue
		case ReuseFresh, ReuseStale:
			it := prev
			it.ID, it.Name, it.Sub, it.Owner, it.Path, it.Identity = id, name, kind, j.cache.Owner, j.path, identity
			it.Kind, it.Reused, it.MeasuredAt, it.StaleReason = KindDir, true, measured, d.Reason
			it.Mount, it.Dangling, it.InUse = "", false, false
			if evict == "" || evict != prev.Evict {
				it.Idle = nil // the carried buckets belong to another mode
			}
			it.Evict = evict
			items = append(items, it)
			if d.Action == ReuseStale {
				snap.Warns = append(snap.Warns, "dir "+j.path+": walk skipped ("+d.Reason+"), size as of "+o.Now.Sub(measured).Round(time.Minute).String()+" ago")
			}
			continue
		}
		budget := c.WalkBudgetDur() - time.Since(start)
		st, cause, err := walkWithLimits(ctx, budget, pressure, c.IOPressureLimit(), pressEvery,
			func(wctx context.Context) (DirStat, error) { return walker(wctx, j.path, c.Walkers(), evict, o.Now) })
		if err != nil {
			snap.Partial = true
			snap.Warns = append(snap.Warns, "dir "+j.path+": "+err.Error())
			continue
		}
		it := Item{
			ID: id, Name: name, Kind: KindDir, Sub: kind, Owner: j.cache.Owner,
			Size: st.Size, Files: st.Files, LastUsed: st.Newest, Path: j.path, Partial: st.Partial,
			MeasuredAt: o.Now, Evict: evict, Idle: st.Idle, Checkouts: st.Checkouts, Identity: identity,
		}
		switch {
		case cause != nil: // cut short: a lower bound, retried after `every`
			it.Partial, it.StaleReason = true, cause.Error()
			snap.Partial = true
			snap.Warns = append(snap.Warns, "dir "+j.path+": "+cause.Error()+", size is a lower bound")
		case st.Partial:
			snap.Partial = true
			snap.Warns = append(snap.Warns, "dir "+j.path+": some entries unreadable, size is a lower bound")
		}
		items = append(items, it)
	}
	return items
}

// diskBurst is the largest 30-minute rise of used bytes on d in the last 7 days (forecast.BurstWindow)
// of history plus this scan.
func diskBurst(d Disk, history []*Snapshot, now time.Time) int64 {
	pts := []forecast.Point{{T: now, V: d.Used}}
	for _, h := range history {
		if hd := h.Disk(d.Mount); hd != nil {
			pts = append(pts, forecast.Point{T: h.Time, V: hd.Used})
		}
	}
	return forecast.Burst(pts, now, forecast.BurstWindow, forecast.BurstGap)
}
