package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v4"

	"github.com/your-moon/silo/internal/units"
)

// Budget is what an owner is expected to hold. It is informational (page and report only) unless Enforce is
// true: only an enforced budget ranks the owner's items first when a disk is short, raises an alert and gets
// its own budget plan. A number nobody chose must not decide what is evicted.
type Budget struct {
	Owner   string `yaml:"owner"`
	Max     string `yaml:"max"`
	Enforce bool   `yaml:"enforce"`
	Bytes   int64  `yaml:"-"`
}

type Alerts struct {
	WebhookURL string  `yaml:"webhook_url"`
	WarnPct    float64 `yaml:"warn_pct"`
	CritPct    float64 `yaml:"crit_pct"`
	DaysFull   float64 `yaml:"days_full"`
}

type Cache struct {
	Name  string `yaml:"name"`
	Path  string `yaml:"path"`
	Owner string `yaml:"owner"`
	Kind  string `yaml:"kind"`  // proxy | build-cache | job-cache
	Every string `yaml:"every"` // walk at most this often (Go duration, e.g. 6h); empty = every scan
	Clean bool   `yaml:"clean"` // apply may empty this directory (its children, never the directory itself); default: measure only
	// Evict says how apply may free a clean: true cache: whole (empty it, the default), children (delete the
	// direct children idle longest first), files (delete the files idle longest first) or checkouts (delete the
	// git checkouts, directories holding .git at any depth, idle longest first) or gradle (each item is a Gradle user
	// home, evicted by unit, cheapest to refill and stalest first; an item that is no Gradle home stays whole). A glob entry can
	// limit it to the matches whose base name matches evict_match; the other matches stay whole.
	Evict      string `yaml:"evict"`
	EvictMatch string `yaml:"evict_match"`
	// Exclude drops glob matches whose base name matches it, so a sub-part can get its own entry
	// (e.g. ci-go-cache-*: its build/ is evicted by file, its mod/ must never be, see below).
	Exclude string `yaml:"exclude"`
	// Identity is the fleet-wide name of this cache, so the pool page can see "the same cache" on hosts whose
	// entries are named differently (ci-1 host-tmp/*, ci-2 ci-cache/*). Default: the entry's name.
	// A glob entry's matches are named <identity>/<base name of the match>.
	Identity string `yaml:"identity"`

	EveryDur  time.Duration `yaml:"-"`
	evictRe   *regexp.Regexp
	excludeRe *regexp.Regexp
}

// Excludes reports whether this entry's exclude rule drops path.
func (c Cache) Excludes(path string) bool {
	return c.excludeRe != nil && c.excludeRe.MatchString(filepath.Base(path))
}

// Excluded reports whether any entry whose pattern matches path excludes it. apply
// refuses such a path even though it matches a clean: true glob.
func (c *Config) Excluded(path string) bool {
	if _, ok := c.ServiceAt(path); ok {
		return true
	}
	for _, ch := range c.Caches {
		if ok, _ := filepath.Match(ch.Path, path); ok && ch.Excludes(path) {
			return true
		}
	}
	return false
}

const (
	EvictWhole    = "whole"
	EvictChildren = "children"
	EvictFiles    = "files"
	// EvictCheckouts: a unit is a directory that contains .git, found anywhere under the cache path (runner
	// builds/<token>/<slot>/<namespace...>/<project>); namespaces nest, so direct children are not the unit.
	EvictCheckouts = "checkouts"
	// EvictGradle: the cache's items are Gradle user homes, evicted in parts (build cache entries, wrapper
	// dists, per-version caches, daemon logs, transforms, the dependency downloads last) by gradlehome's units.
	EvictGradle = "gradle"
)

// EvictFor is the eviction mode for one matched path of the entry.
func (c Cache) EvictFor(path string) string {
	if c.Evict == "" || c.Evict == EvictWhole {
		return EvictWhole
	}
	if c.evictRe != nil && !c.evictRe.MatchString(filepath.Base(path)) {
		return EvictWhole
	}
	return c.Evict
}

// Disk sets the free space the cleanup keeps on one mount.
type Disk struct {
	Mount   string `yaml:"mount"`
	MinFree string `yaml:"min_free"`
	Bytes   int64  `yaml:"-"`
}

// Apply holds what `silo apply` is allowed beyond the built-in rules.
type Apply struct {
	// Volumes are regexes of named Docker volumes apply may remove. Runner cache
	// volumes and anonymous volumes are always allowed; any other named volume may
	// hold data and is skipped unless it matches one of these.
	Volumes []string `yaml:"volumes"`

	volumeRe []*regexp.Regexp
}

// Guest names a libvirt guest disk file on this host and the host name the guest reports: the fallback when
// the scan user cannot read /etc/libvirt/qemu. Config wins over discovery.
type Guest struct {
	Disk string `yaml:"disk"`
	Host string `yaml:"host"`
}

// Service kinds. A service is shared cache infrastructure many hosts use: always measure only.
const (
	ServiceMirror   = "mirror"
	ServiceProxy    = "proxy"
	ServiceBuildkit = "buildkit"
)

// Service is a fleet-wide shared cache service (registry mirror, Go/npm proxy, BuildKit). Its host measures
// it; apply never touches it and it counts against no owner budget.
type Service struct {
	Name      string   `yaml:"name"`
	Host      string   `yaml:"host"`
	Path      string   `yaml:"path"`      // a directory the host measures, or
	Container string   `yaml:"container"` // a container/volume name whose size the host's Docker data already shows
	Kind      string   `yaml:"kind"`      // mirror | proxy | buildkit
	Serves    []string `yaml:"serves"`    // host names or group names that use it
}

// ServiceOwner is the owner label of a service's items; they are never in an owner total.
const ServiceOwner = "shared-service"

type OwnerRule struct {
	Match string `yaml:"match"`
	Owner string `yaml:"owner"`
	Kind  string `yaml:"kind"` // optional: image | volume | buildcache | dir
	re    *regexp.Regexp
}

type Keep struct {
	Image  string `yaml:"image"`
	Volume string `yaml:"volume"`
	Path   string `yaml:"path"`
}

type Config struct {
	Caches         []Cache            `yaml:"caches"`
	Owners         []OwnerRule        `yaml:"owners"`
	Keep           []Keep             `yaml:"keep"`
	Docker         *bool              `yaml:"docker"`
	DockerCommand  string             `yaml:"docker_command"`
	BuildxBuilders []string           `yaml:"buildx_builders"`
	BuilderMounts  map[string]string  `yaml:"builder_mounts"`
	Projects       map[string]string  `yaml:"projects"`
	TmpfsMounts    []string           `yaml:"tmpfs_mounts"`
	Budgets        []Budget           `yaml:"budgets"`
	Alerts         Alerts             `yaml:"alerts"`
	Apply          Apply              `yaml:"apply"`
	Disks          []Disk             `yaml:"disks"`           // per-mount min_free; default max(10GiB, 5% of the disk)
	Weights        map[string]float64 `yaml:"weights"`         // cost to refill by class: checkout, image, proxy, cache, buildkit
	ScanInterval   string             `yaml:"scan_interval"`   // how often the timer runs; stale = 3 intervals
	RegistryHosts  []string           `yaml:"registry_hosts"`  // image repos under these map to their project path
	WalkWorkers    int                `yaml:"walk_workers"`    // fastwalk threads for the one walk at a time; default 4
	MaxIOPressure  float64            `yaml:"max_io_pressure"` // skip walks while /proc/pressure/io "full avg10" is at or above this; default 20
	WalkBudget     string             `yaml:"walk_budget"`     // wall time per scan after which due walks are reused; default 3m
	Mode           string             `yaml:"mode"`            // auto (default) | observe (apply only logs "would evict") | paused (apply exits at once)
	Guests         []Guest            `yaml:"guests"`          // libvirt guest disks on this host (fallback for discovery)
	VMUUID         string             `yaml:"vm_uuid"`         // this guest's libvirt domain UUID when /sys/class/dmi/id/product_uuid is not readable
	GuestHeadroom  *bool              `yaml:"guest_headroom"`  // default false: guests' possible growth only raises an alert; true also reserves it (evicts ahead of it)
	Services       []Service          `yaml:"services"`        // fleet level: shared cache services, measure only
	Prewarm        Prewarm            `yaml:"prewarm"`         // CI base images apply keeps pulled while the host is idle
	Databases      Databases          `yaml:"databases"`       // warm throwaway databases for CI jobs (silo db)
	BuildCache     *BuildCache        `yaml:"build_cache"`     // pool server: the remote build cache store (Gradle HTTP cache today); nil = off
	GradleRO       *GradleRO          `yaml:"gradle_ro_cache"` // this host: a read-only Gradle dependency cache (GRADLE_RO_DEP_CACHE) built from its Gradle homes; nil = off

	keepRe []keepRe
}

// BuildCache configures the remote build cache store the pool server serves. The directory is also a
// Silo-managed cache item (job-cache, evict: files), so the normal plan frees it, oldest used entries first,
// when the disk is short; like every clean: true entry it is narrowed by the host's local file.
type BuildCache struct {
	Dir      string `yaml:"dir"`       // absolute, clean; the server writes here
	MaxEntry string `yaml:"max_entry"` // size cap of one entry, default 100MiB
	// MaxSize is the size cap of the whole store: the server deletes the least recently used entries down to 85% of
	// it when a store goes over. Empty or 0B = no cap, only `silo apply` frees it.
	MaxSize string `yaml:"max_size,omitempty"`
}

// BuildCacheMaxEntry is the entry cap in bytes (default 100 MiB).
func (c *Config) BuildCacheMaxEntry() int64 {
	if c.BuildCache != nil && c.BuildCache.MaxEntry != "" {
		if n, err := units.Parse(c.BuildCache.MaxEntry); err == nil && n > 0 {
			return n
		}
	}
	return 100 << 20
}

// BuildCacheMaxSize is the cap of the whole store in bytes, 0 for none (the default).
func (c *Config) BuildCacheMaxSize() int64 {
	if c.BuildCache != nil && c.BuildCache.MaxSize != "" {
		if n, err := units.Parse(c.BuildCache.MaxSize); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// GradleRO tells `silo apply` to keep a read-only dependency cache for jobs on this host: the union of the
// downloaded dependencies of the Gradle homes matching From, rebuilt at most daily and only when a home
// changed, written as generations under To with To/current pointing at the newest.
type GradleRO struct {
	From []string `yaml:"from"` // globs of Gradle user homes
	To   string   `yaml:"to"`   // absolute directory the apply unit may write
}

// Prewarm lists the images each apply cycle may pull when one is missing, one per cycle, only while every
// disk is above its headroom (plus hysteresis) and the disk is not under I/O pressure. Pulled images match
// the keep rules in practice (list them there too); the default is empty: nothing is pulled.
type Prewarm struct {
	Images []string `yaml:"images"` // full references the Docker API can pull, e.g. docker.io/library/golang:1.24
	When   string   `yaml:"when"`   // idle (the only value; default)
}

type keepRe struct {
	kind string
	re   *regexp.Regexp
}

func (c *Config) DockerEnabled() bool { return c.Docker == nil || *c.Docker }

func (c *Config) DockerCmd() []string {
	if strings.TrimSpace(c.DockerCommand) == "" {
		return []string{"docker"}
	}
	return strings.Fields(c.DockerCommand)
}

func glob(p string) (*regexp.Regexp, error) {
	parts := strings.Split(p, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return regexp.Compile("^" + strings.Join(parts, ".*") + "$")
}

// Default returns the config used when no file is given.
func Default() *Config {
	c := &Config{}
	_ = c.compile()
	return c
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(b, false)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse reads a config from YAML text and compiles it. strict also rejects keys
// the config does not know (a typo in a fleet file must not be silently ignored).
func Parse(b []byte, strict bool) (*Config, error) {
	c := &Config{}
	var err error
	if strict {
		err = yaml.Load(b, c, yaml.WithKnownFields())
	} else {
		err = yaml.Unmarshal(b, c)
	}
	if err != nil {
		return nil, err
	}
	if err := c.compile(); err != nil {
		return nil, err
	}
	return c, nil
}

// Modes of a host. auto cleans as configured, observe plans and only logs what it would evict, paused does nothing.
const (
	ModeAuto    = "auto"
	ModeObserve = "observe"
	ModePaused  = "paused"
)

// EffectiveMode is Mode with the default (auto) filled in.
func (c *Config) EffectiveMode() string {
	if c.Mode == "" {
		return ModeAuto
	}
	return c.Mode
}

func (c *Config) Interval() time.Duration {
	if d, err := time.ParseDuration(c.ScanInterval); err == nil && d > 0 {
		return d
	}
	return 15 * time.Minute
}

// Walkers is the fastwalk thread count (default 4).
func (c *Config) Walkers() int {
	if c.WalkWorkers > 0 {
		return c.WalkWorkers
	}
	return 4
}

// IOPressureLimit is the "full avg10" percentage at which walks back off (default 20).
func (c *Config) IOPressureLimit() float64 {
	if c.MaxIOPressure > 0 {
		return c.MaxIOPressure
	}
	return 20
}

// WalkBudgetDur is the per-scan wall time allowed for walking (default 3m).
func (c *Config) WalkBudgetDur() time.Duration {
	if d, err := time.ParseDuration(c.WalkBudget); err == nil && d > 0 {
		return d
	}
	return 3 * time.Minute
}

func (c *Config) Thresholds() Alerts {
	a := c.Alerts
	if a.WarnPct <= 0 {
		a.WarnPct = 85
	}
	if a.CritPct <= 0 {
		a.CritPct = 95
	}
	if a.DaysFull <= 0 {
		a.DaysFull = 7
	}
	return a
}

// Registries are the container registry hosts whose image repositories name a project (registry_hosts).
// Empty by default: no image is then mapped to a project path.
func (c *Config) Registries() []string { return c.RegistryHosts }

// BudgetFor returns the budget of owner: its own line, else the "*" line.
func BudgetFor(budgets []Budget, owner string) (Budget, bool) {
	var star *Budget
	for i := range budgets {
		if budgets[i].Owner == owner {
			return budgets[i], true
		}
		if budgets[i].Owner == "*" {
			star = &budgets[i]
		}
	}
	if star != nil {
		return *star, true
	}
	return Budget{}, false
}

// VolumeRegexes are the compiled apply.volumes patterns.
func (c *Config) VolumeRegexes() []*regexp.Regexp { return c.Apply.volumeRe }

// CleanPaths are the path patterns (globs allowed) of the cache entries marked
// `clean: true`. The shared BuildKit state (kind build-cache) is never listed,
// even when marked.
func (c *Config) CleanPaths() []string {
	var out []string
	for _, ch := range c.Caches {
		if ch.Clean && ch.Kind != "build-cache" {
			out = append(out, ch.Path)
		}
	}
	return out
}

// CleanRoots are the directories apply needs write access to, one per clean
// entry, sorted and without duplicates: a plain path is itself, a glob is the
// parent of its first wildcard component. install.sh writes them into the
// apply unit's ReadWritePaths, so the sandbox is the last safety net.
func (c *Config) CleanRoots() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range c.CleanPaths() {
		if i := strings.IndexAny(p, "*?["); i >= 0 {
			p = p[:strings.LastIndex(p[:i], "/")+1]
			p = strings.TrimSuffix(p, "/")
		}
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if g := c.GradleRO; g != nil && !seen[g.To] {
		out = append(out, g.To)
	}
	sort.Strings(out)
	return out
}

// DefaultMinFree is the floor of free space when `disks:` does not name the mount.
const DefaultMinFree = 10 << 30

// MinFree is the free space to keep on mount: its `disks:` line, else the
// larger of 10GiB and 5% of the disk.
func (c *Config) MinFree(mount string, diskSize int64) int64 {
	for _, d := range c.Disks {
		if d.Mount == mount {
			return d.Bytes
		}
	}
	if five := diskSize / 20; five > DefaultMinFree {
		return five
	}
	return DefaultMinFree
}

// Default weights: how costly one idle byte is to refill (higher goes last).
var DefaultWeights = map[string]float64{"checkout": 0.5, "image": 1, "proxy": 2, "cache": 4, "buildkit": 4}

// Weight is the refill-cost weight of a class, with config overrides.
func (c *Config) Weight(class string) float64 {
	if w := c.Weights[class]; w > 0 {
		return w
	}
	if w, ok := DefaultWeights[class]; ok {
		return w
	}
	return 4
}

func (c *Config) compile() error {
	if err := c.compileFleetKeys(); err != nil {
		return err
	}
	if _, err := c.PostgresOrDefault(); err != nil {
		return err
	}
	if err := c.compileBuildCache(); err != nil {
		return err
	}
	if g := c.GradleRO; g != nil {
		if !filepath.IsAbs(g.To) || filepath.Clean(g.To) != g.To || g.To == "/" {
			return fmt.Errorf("gradle_ro_cache.to: %q is not a clean absolute path", g.To)
		}
		if len(g.From) == 0 {
			return fmt.Errorf("gradle_ro_cache.from: need at least one glob of Gradle homes")
		}
		for _, f := range g.From {
			if !filepath.IsAbs(f) {
				return fmt.Errorf("gradle_ro_cache.from: %q is not an absolute glob", f)
			}
		}
	}
	switch c.Mode {
	case "", ModeAuto, ModeObserve, ModePaused:
	default:
		return fmt.Errorf("mode: %q is not auto, observe or paused", c.Mode)
	}
	for i := range c.Disks {
		n, err := units.Parse(c.Disks[i].MinFree)
		if err != nil || n <= 0 || c.Disks[i].Mount == "" {
			return fmt.Errorf("disks[%d]: need mount and a min_free size, got %q", i, c.Disks[i].MinFree)
		}
		c.Disks[i].Bytes = n
	}
	for k, w := range c.Weights {
		if w <= 0 {
			return fmt.Errorf("weights.%s: must be above 0", k)
		}
	}
	c.Apply.volumeRe = nil
	for i, v := range c.Apply.Volumes {
		re, err := regexp.Compile(v)
		if err != nil {
			return fmt.Errorf("apply.volumes[%d]: %w", i, err)
		}
		c.Apply.volumeRe = append(c.Apply.volumeRe, re)
	}
	for i := range c.Caches {
		ch := &c.Caches[i]
		switch ch.Evict {
		case "", EvictWhole, EvictChildren, EvictFiles, EvictCheckouts, EvictGradle:
		default:
			return fmt.Errorf("caches[%d].evict: %q is not whole, children, files, checkouts or gradle", i, ch.Evict)
		}
		ch.excludeRe = nil
		if ch.Exclude != "" {
			re, err := regexp.Compile(ch.Exclude)
			if err != nil {
				return fmt.Errorf("caches[%d].exclude: %w", i, err)
			}
			ch.excludeRe = re
		}
		ch.evictRe = nil
		if ch.EvictMatch != "" {
			re, err := regexp.Compile(ch.EvictMatch)
			if err != nil {
				return fmt.Errorf("caches[%d].evict_match: %w", i, err)
			}
			ch.evictRe = re
		}
		if ch.Evict != "" && ch.Evict != EvictWhole && !ch.Clean {
			return fmt.Errorf("caches[%d].evict: %s needs clean: true", i, ch.Evict)
		}
		c.Caches[i].EveryDur = 0
		if e := strings.TrimSpace(c.Caches[i].Every); e != "" {
			d, err := time.ParseDuration(e)
			if err != nil || d < 0 {
				return fmt.Errorf("caches[%d].every: bad duration %q", i, e)
			}
			c.Caches[i].EveryDur = d
		}
	}
	switch c.Prewarm.When {
	case "", "idle":
	default:
		return fmt.Errorf("prewarm.when: %q is not idle", c.Prewarm.When)
	}
	for i, img := range c.Prewarm.Images {
		if strings.TrimSpace(img) == "" || strings.ContainsAny(img, " \t") {
			return fmt.Errorf("prewarm.images[%d]: %q is not an image reference", i, img)
		}
	}
	if c.WalkBudget != "" {
		if d, err := time.ParseDuration(c.WalkBudget); err != nil || d <= 0 {
			return fmt.Errorf("walk_budget: bad duration %q", c.WalkBudget)
		}
	}
	for i := range c.Budgets {
		n, err := units.Parse(c.Budgets[i].Max)
		if err != nil || n <= 0 {
			return fmt.Errorf("budgets[%d].max: bad size %q", i, c.Budgets[i].Max)
		}
		if c.Budgets[i].Owner == "" {
			return fmt.Errorf("budgets[%d]: owner is empty", i)
		}
		c.Budgets[i].Bytes = n
	}
	for i := range c.Owners {
		re, err := regexp.Compile(c.Owners[i].Match)
		if err != nil {
			return fmt.Errorf("owners[%d].match: %w", i, err)
		}
		c.Owners[i].re = re
	}
	c.keepRe = nil
	for i, k := range c.Keep {
		for kind, pat := range map[string]string{"image": k.Image, "volume": k.Volume, "path": k.Path} {
			if pat == "" {
				continue
			}
			re, err := glob(pat)
			if err != nil {
				return fmt.Errorf("keep[%d]: %w", i, err)
			}
			c.keepRe = append(c.keepRe, keepRe{kind, re})
		}
	}
	return nil
}

// OwnerFor returns the first owner rule (of this kind, if the rule names one)
// matching any of the given strings.
func (c *Config) OwnerFor(kind string, candidates ...string) (string, bool) {
	for _, r := range c.Owners {
		if r.Kind != "" && r.Kind != kind {
			continue
		}
		for _, s := range candidates {
			if s != "" && r.re.MatchString(s) {
				return r.Owner, true
			}
		}
	}
	return "", false
}

// Keeps reports whether a keep rule of the given kind ("image", "volume",
// "path") matches name. Image names are also tried without the docker.io
// prefix so `node:*` matches `docker.io/library/node:22`.
func (c *Config) Keeps(kind, name string) bool {
	names := []string{name}
	if kind == "image" {
		short := strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/")
		names = append(names, short)
		// An image the host pre-warms is kept: pulling it every cycle only to evict it would be absurd.
		for _, img := range c.Prewarm.Images {
			if NormalizeImage(img) == NormalizeImage(name) {
				return true
			}
		}
	}
	for _, k := range c.keepRe {
		if k.kind != kind {
			continue
		}
		for _, n := range names {
			if k.re.MatchString(n) {
				return true
			}
		}
	}
	return false
}

// NormalizeImage makes two spellings of one Docker Hub image equal: docker.io/library/golang:1.24,
// library/golang:1.24 and golang:1.24 (an untagged name is :latest; a digest reference keeps its digest).
func NormalizeImage(ref string) string {
	ref = strings.TrimPrefix(ref, "index.docker.io/")
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "docker.io/"), "library/")
	if strings.Contains(ref, "@") {
		return ref
	}
	if i := strings.LastIndexByte(ref, ':'); i < 0 || i < strings.LastIndexByte(ref, '/') {
		ref += ":latest"
	}
	return ref
}

// GuestHeadroomOn reports whether a disk that backs guest disk files also reserves what its guests may still
// grow (default off). Off is right when the guests' writes land on the backing disk as they happen: the disk's
// own burst already measures them and the 5-minute cleanup follows real use, so reserving all their free space
// ahead of time would evict warm cache for growth that may never come. The overcommit alert stays on either way.
func (c *Config) GuestHeadroomOn() bool { return c.GuestHeadroom != nil && *c.GuestHeadroom }

// ServiceAt returns the service whose path is p or holds p.
func (c *Config) ServiceAt(p string) (Service, bool) {
	for _, s := range c.Services {
		if s.Path != "" && (p == s.Path || strings.HasPrefix(p, s.Path+"/")) {
			return s, true
		}
	}
	return Service{}, false
}

// ServicesOn lists the services this host measures.
func (c *Config) ServicesOn(host string) []Service {
	var out []Service
	for _, s := range c.Services {
		if s.Host == host {
			out = append(out, s)
		}
	}
	return out
}

// ServiceCaches are the services of host that have a path, as measure-only cache entries, for the paths no
// `caches:` entry names already (those entries measure the service; the scan marks the item).
func (c *Config) ServiceCaches(host string) []Cache {
	have := map[string]bool{}
	for _, ch := range c.Caches {
		have[ch.Path] = true
	}
	var out []Cache
	for _, s := range c.ServicesOn(host) {
		if s.Path == "" || have[s.Path] {
			continue
		}
		kind, every := "proxy", time.Hour
		if s.Kind == ServiceBuildkit {
			kind, every = "build-cache", 6*time.Hour
		}
		out = append(out, Cache{Name: s.Name, Path: s.Path, Owner: ServiceOwner, Kind: kind, EveryDur: every})
	}
	return out
}

func (c *Config) compileFleetKeys() error {
	seen := map[string]bool{}
	for i, g := range c.Guests {
		if !filepath.IsAbs(g.Disk) || filepath.Clean(g.Disk) != g.Disk || g.Host == "" {
			return fmt.Errorf("guests[%d]: need a clean absolute disk path and a host, got %q %q", i, g.Disk, g.Host)
		}
	}
	for i, s := range c.Services {
		switch {
		case s.Name == "" || s.Host == "":
			return fmt.Errorf("services[%d]: name and host are required", i)
		case seen[s.Name]:
			return fmt.Errorf("services[%d]: name %q is listed twice", i, s.Name)
		}
		seen[s.Name] = true
		switch s.Kind {
		case ServiceMirror, ServiceProxy, ServiceBuildkit:
		default:
			return fmt.Errorf("services[%d].kind: %q is not mirror, proxy or buildkit", i, s.Kind)
		}
		if (s.Path == "") == (s.Container == "") {
			return fmt.Errorf("services[%d] %s: set exactly one of path and container", i, s.Name)
		}
		if s.Path != "" && (!filepath.IsAbs(s.Path) || filepath.Clean(s.Path) != s.Path) {
			return fmt.Errorf("services[%d].path: %q is not a clean absolute path", i, s.Path)
		}
		for _, w := range s.Serves {
			if w == "" {
				return fmt.Errorf("services[%d].serves: empty name", i)
			}
		}
		if s.Path != "" {
			for _, ch := range c.Caches {
				if ch.Clean {
					if ok, _ := filepath.Match(ch.Path, s.Path); ok {
						return fmt.Errorf("services[%d] %s: path is under the clean: true entry %q; a service is measure only", i, s.Name, ch.Name)
					}
				}
			}
		}
	}
	return nil
}

// Databases configures the per-host warm database engines `silo db serve` manages.
type Databases struct {
	Postgres *PostgresDB `yaml:"postgres"`
}

// PostgresDB is the warm Postgres engine of a host: one container on a tmpfs data directory.
type PostgresDB struct {
	Image        string `yaml:"image"`            // default postgres:18 (templates use STRATEGY FILE_COPY, which needs 15+)
	TmpfsSize    string `yaml:"tmpfs_size"`       // RAM cap of the data directory, default 4GiB
	MaxTemplates int    `yaml:"max_templates"`    // default 64: the idlest template goes first when more exist; -1 = no count limit, only RAM evicts
	MaxLeases    int    `yaml:"max_leases"`       // default 32 live leases per host
	Port         int    `yaml:"port"`             // host port on 127.0.0.1 and the docker bridge, default 54329
	Spares       *int   `yaml:"spares,omitempty"` // ready copies kept per recently leased template, 0 to 8, default 2; 0 = none
}

// Defaults of the engine, applied by PostgresOrDefault.
const (
	DefaultPGImage        = "postgres:18"
	DefaultPGTmpfs        = 4 << 30
	DefaultPGMaxTemplates = 64 // a guard against thousands of small ones: RAM is the limit that should bind
	DefaultPGMaxLeases    = 32
	DefaultPGPort         = 54329

	DefaultSpares = 2
	MaxSpares     = 8 // each one is a whole copy of its template in RAM
)

// PGSettings are the engine settings with every default filled in.
type PGSettings struct {
	Image        string
	TmpfsBytes   int64
	MaxTemplates int // -1 = no count limit
	MaxLeases    int
	Port         int
	Spares       int // ready copies per recently leased template, 0 = none
}

// PostgresOrDefault is the postgres engine of this host with defaults; it works with no databases: block at all.
func (c *Config) PostgresOrDefault() (PGSettings, error) {
	s := PGSettings{Image: DefaultPGImage, TmpfsBytes: DefaultPGTmpfs, MaxTemplates: DefaultPGMaxTemplates, MaxLeases: DefaultPGMaxLeases, Port: DefaultPGPort, Spares: DefaultSpares}
	p := c.Databases.Postgres
	if p == nil {
		return s, nil
	}
	if p.Image != "" {
		s.Image = p.Image
	}
	if p.TmpfsSize != "" {
		n, err := units.Parse(p.TmpfsSize)
		if err != nil || n < 256<<20 {
			return s, fmt.Errorf("databases.postgres.tmpfs_size %q: need a size of at least 256MiB", p.TmpfsSize)
		}
		s.TmpfsBytes = n
	}
	for _, f := range []struct {
		name string
		in   int
		out  *int
	}{{"max_templates", p.MaxTemplates, &s.MaxTemplates}, {"max_leases", p.MaxLeases, &s.MaxLeases}, {"port", p.Port, &s.Port}} {
		if f.in == -1 && f.name == "max_templates" {
			*f.out = -1
			continue
		}
		if f.in < 0 {
			return s, fmt.Errorf("databases.postgres.%s: %d is negative", f.name, f.in)
		}
		if f.in > 0 {
			*f.out = f.in
		}
	}
	if p.Spares != nil {
		if *p.Spares < 0 || *p.Spares > MaxSpares {
			return s, fmt.Errorf("databases.postgres.spares: %d is not between 0 and %d", *p.Spares, MaxSpares)
		}
		s.Spares = *p.Spares
	}
	return s, nil
}

// compileBuildCache checks build_cache and adds its directory as a clean: true, evict: files cache entry unless
// the file already lists that path (so a different mode there wins, and a second compile adds nothing).
func (c *Config) compileBuildCache() error {
	b := c.BuildCache
	if b == nil {
		return nil
	}
	if !filepath.IsAbs(b.Dir) || filepath.Clean(b.Dir) != b.Dir || b.Dir == "/" {
		return fmt.Errorf("build_cache.dir: %q is not a clean absolute path", b.Dir)
	}
	if b.MaxEntry != "" {
		if n, err := units.Parse(b.MaxEntry); err != nil || n <= 0 {
			return fmt.Errorf("build_cache.max_entry: bad size %q", b.MaxEntry)
		}
	}
	if b.MaxSize != "" {
		if n, err := units.Parse(b.MaxSize); err != nil || n < 0 {
			return fmt.Errorf("build_cache.max_size: bad size %q", b.MaxSize)
		}
	}
	for _, ch := range c.Caches {
		if ch.Path == b.Dir {
			return nil
		}
	}
	c.Caches = append(c.Caches, Cache{Name: "build-cache", Path: b.Dir, Owner: "ci-shared", Kind: "job-cache", Clean: true,
		Evict: EvictFiles, Every: "1h", Identity: "build-cache"})
	return nil
}
