// Package pool is the HTTP side of silo: it stores snapshots pushed by
// hosts and renders the pool dashboard. Reads are open (bind it to the LAN);
// writes need a bearer token.
package pool

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/your-moon/silo/deploy"
	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/fleet"
	"github.com/your-moon/silo/internal/gitlab"
	"github.com/your-moon/silo/internal/hosts"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/jobs"
	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/ratelimit"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
	"github.com/your-moon/silo/internal/topo"
	"github.com/your-moon/silo/internal/version"
)

const (
	MaxBody       = 32 << 20
	DefaultKeep   = state.DefaultRetention // thinned by state.Retain: all for 7 d, hourly to 14 d, daily to 90 d
	PlanTarget    = 0                      // no hard cap on the pages: each disk's headroom decides
	maxFutureSkew = 10 * time.Minute
	// MaxJobsPerSnapshot is above a first read of 7 days on a busy runner (400 a day).
	MaxJobsPerSnapshot = 50000
)

var reHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func ValidHost(h string) bool { return reHost.MatchString(h) && !strings.Contains(h, "..") }

type Server struct {
	Data  string
	Token string // the legacy shared push token; empty or NoLegacy: off
	Cfg   *config.Config
	Keep  time.Duration
	Now   func() time.Time

	Hosts           *hosts.Store        // DATA/hosts.json
	NoLegacy        bool                // refuse the shared token even for hosts that have not joined
	EnrollTokenFile string              // /etc/silo/enroll-token; empty or missing: joining is off
	FleetPath       string              // /etc/silo/fleet.yaml; empty or missing: no central config
	BinaryPath      string              // served at /download/silo; default this executable (linux/amd64 only)
	Version         string              // this server's build, hosts on another one are flagged
	Deploy          fs.FS               // installer and units; default the embedded ones
	Alerts          *alerts.Dispatcher  // sends fleet.yaml alerts.routes webhooks; Serve runs it
	Memo            *memo.Service       // DATA/memo, job tokens verified against fleet.yaml gitlab_url
	BuildCache      *buildcache.Service // build_cache.dir of the serve config: remote build cache (Gradle); nil = off

	GitLab   *gitlab.Reader       // asks fleet.yaml's gitlab_url about pipelines; nil without a token
	canceler *gitlab.AutoCanceler // cancels redundant pipelines as fleet.yaml's auto_cancel says; set with GitLab

	// CacheStatsFrom is the address of the pool server that holds the build cache and the memo records, for a server
	// that only shows pages. Serve asks it, and its numbers stand in where this server has none. Empty: off.
	CacheStatsFrom string

	hostLocksMu sync.Mutex
	hostLocks   map[string]*sync.Mutex // per-host store lock (save + compact)
	loadLocksMu sync.Mutex
	loadLocks   map[string]*sync.Mutex // per-host load singleflight so concurrent requests never stampede Read
	viewMu      sync.Mutex             // singleflight for fleetView rebuilds
	mu          sync.Mutex
	psi         map[string]topo.Sample // each host's own I/O pressure as it last reported it with a config fetch
	cache       map[string]*loadedEntry
	jobCache    map[string]jobsEntry // each host's job record, re-read only when its file changed
	gen         atomic.Uint64        // bumped by every push, join and invalidation: the fleet view is rebuilt after it
	view        *fleetView
	fleet       fleetState
	joinFails   ratelimit.Keyed // failed enroll-token checks per client address
	binSum      binSum
	upstream    atomic.Pointer[cacheStats] // the last answer of CacheStatsFrom
	upstreamRev atomic.Uint64              // bumped when that answer changed
}

func New(data, token string, cfg *config.Config) *Server {
	s := &Server{Data: data, Token: token, Cfg: cfg, Keep: DefaultKeep, Now: time.Now, cache: map[string]*loadedEntry{}, psi: map[string]topo.Sample{},
		Hosts: hosts.NewStore(filepath.Join(data, "hosts.json")), Version: version.Version, Deploy: deploy.FS,
		joinFails: ratelimit.Keyed{N: JoinPerMinute, Window: time.Minute}}
	s.Memo = memo.NewService(filepath.Join(data, "memo"), s.gitlabURL)
	if cfg != nil && cfg.BuildCache != nil {
		s.BuildCache = buildcache.NewService(cfg.BuildCache.Dir, cfg.BuildCacheMaxEntry(), s.Memo.V)
		s.BuildCache.Store.MaxSize = cfg.BuildCacheMaxSize()
	}
	s.Alerts = alerts.NewDispatcher(data)
	s.Alerts.Routes = s.routes
	s.Alerts.Firing = s.firing
	return s
}

// AskGitLab makes the server read titles, branches, job names and results from GitLab. token is called before every
// round of questions. Serve runs it.
func (s *Server) AskGitLab(token func() (string, error)) {
	r := gitlab.New(filepath.Join(s.Data, "gitlab.json"))
	r.Base, r.Token, r.Now = s.gitlabURL, token, func() time.Time { return s.Now() }
	r.Want = func() []gitlab.Ref {
		var out []gitlab.Ref
		for _, p := range s.allPipelines(s.current()) {
			if p.ProjectID > 0 {
				out = append(out, gitlab.Ref{Project: p.ProjectID, Pipeline: p.ID, End: p.End})
			}
		}
		return out
	}
	r.Open = s.openProjects
	s.GitLab, s.canceler = r, s.newAutoCanceler(r)
}

// openProjects are those with a pipeline that still runs or that GitLab has not finished, so a job of theirs may wait.
func (s *Server) openProjects() []gitlab.Project {
	var out []gitlab.Project
	seen := map[int64]bool{}
	for _, p := range s.allPipelines(s.current()) {
		i, told := s.GitLab.Get(p.ProjectID, p.ID)
		going := p.Running || told && !i.Settled() && s.Now().Sub(p.End) < 24*time.Hour
		if going && p.ProjectID > 0 && !seen[p.ProjectID] && strings.Contains(p.Project, "/") {
			seen[p.ProjectID] = true
			out = append(out, gitlab.Project{ID: p.ProjectID, Path: p.Project})
		}
	}
	return out
}

// told is what GitLab said about a pipeline, empty when it was not asked.
func (s *Server) told(project, pipeline int64) gitlab.Info {
	i, _ := s.GitLab.Get(project, pipeline)
	return i
}

// gitlabURL is gitlab_url of the current fleet.yaml (empty without one).
func (s *Server) gitlabURL() string {
	if fl, _ := s.Fleet(); fl != nil {
		return fl.GitlabURL()
	}
	return ""
}

// routes are the alert routes of the current fleet.yaml (none without one).
func (s *Server) routes() []alerts.Route {
	if fl, _ := s.Fleet(); fl != nil {
		return fl.Routes()
	}
	return nil
}

// firing is every alert that holds now, with its host's groups.
func (s *Server) firing() []alerts.Firing {
	fl, _ := s.Fleet()
	hs, _ := s.all()
	var out []alerts.Firing
	for _, h := range hs {
		var groups []string
		if fl != nil {
			groups = fl.GroupsOf(h.Name)
		}
		for _, a := range h.Alerts {
			out = append(out, alerts.Firing{Alert: a, Groups: groups})
		}
	}
	return out
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/snapshots", s.postSnapshot)
	mux.HandleFunc("POST /api/v1/pulse", s.postPulse)
	mux.HandleFunc("POST /api/v1/join", s.join)
	mux.HandleFunc("GET /api/v1/config/{host}", s.getConfig)
	mux.HandleFunc("GET /install.sh", s.installScript)
	mux.HandleFunc("GET /deploy/{file}", s.deployFile)
	mux.HandleFunc("GET /download/silo", s.download)
	s.Memo.Register(mux)
	if s.BuildCache != nil {
		s.BuildCache.Register(mux)
	}
	mux.HandleFunc("GET /api/v1/hosts", s.apiHosts)
	mux.HandleFunc("GET /api/v1/cache-stats", s.apiCacheStats)
	mux.HandleFunc("GET /api/v1/pressure", s.apiPressure)
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /healthz", s.healthz)
	s.registerUI(mux)
	return mux
}

const (
	apiTimeout    = 60 * time.Second
	streamTimeout = 5 * time.Minute
)

// withDeadlines applies bounded per-request read/write deadlines instead of global http.Server timeouts so
// large build cache blobs and binary downloads are not cut off at 60 s while API/HTML routes stay tight.
func withDeadlines(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := apiTimeout
		if buildcache.IsStreamPath(r.URL.Path) || r.URL.Path == "/download/silo" ||
			(strings.HasPrefix(r.URL.Path, "/api/v1/memo/") && strings.HasSuffix(r.URL.Path, "/artifact")) {
			d = streamTimeout
		}
		rc := http.NewResponseController(w)
		deadline := time.Now().Add(d)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)
		next.ServeHTTP(w, r)
	})
}

// Serve listens on every address and shuts down gracefully when ctx ends.
func (s *Server) Serve(ctx context.Context, addrs []string) error {
	go s.Alerts.Run(ctx, time.Minute)
	go s.warm()
	if s.GitLab != nil {
		go s.GitLab.Run(ctx)
		go s.AutoCancel(ctx)
	}
	if s.CacheStatsFrom != "" {
		go s.pollCacheStats(ctx)
	}
	srv := &http.Server{
		Handler:           withDeadlines(s.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	var lns []net.Listener
	for _, a := range addrs {
		l, err := net.Listen("tcp", a)
		if err != nil {
			for _, x := range lns {
				x.Close()
			}
			return err
		}
		lns = append(lns, l)
	}
	errc := make(chan error, len(lns))
	for _, l := range lns {
		go func() { errc <- srv.Serve(l) }()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

// warm reads every host once so the first page view after a start is not the one that pays for it.
func (s *Server) warm() { s.all() }

func tokenOK(want, header string) bool {
	got, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || want == "" {
		return false
	}
	a, b := sha256.Sum256([]byte(want)), sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (s *Server) lockHost(name string) func() {
	s.hostLocksMu.Lock()
	if s.hostLocks == nil {
		s.hostLocks = map[string]*sync.Mutex{}
	}
	mu := s.hostLocks[name]
	if mu == nil {
		mu = &sync.Mutex{}
		s.hostLocks[name] = mu
	}
	s.hostLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (s *Server) postSnapshot(w http.ResponseWriter, r *http.Request) {
	who, status, msg := s.whoIs(r.Header.Get("Authorization"))
	if status != 0 {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, msg, status)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
	var snap scan.Snapshot
	if err := json.NewDecoder(r.Body).Decode(&snap); err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "too large") {
			code = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "bad snapshot: "+err.Error(), code)
		return
	}
	if err := Validate(&snap, s.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	if status, msg := s.mayPushAs(who, snap.Host); status != 0 {
		http.Error(w, msg, status)
		return
	}
	if !who.legacy {
		s.Hosts.Touch(who.host, s.Now())
	}
	// The server's clock, not the host's, says when this arrived: staleness and clock skew come from it.
	// Whatever the agent put in these fields is discarded.
	snap.ReceivedAt = s.Now().UTC()
	snap.Replayed = r.Header.Get(push.ReplayHeader) != ""
	st := state.Store{Dir: filepath.Join(s.Data, snap.Host)}
	newJobs := cleanJobs(snap.Jobs, s.Now())
	snap.Jobs = nil // the server's job record is the one copy; the stored snapshot stays small
	unlock := s.lockHost(snap.Host)
	_, err := jobs.Store{Dir: st.Dir}.Add(newJobs, s.Now())
	if err == nil {
		err = st.Save(&snap)
	}
	var pruned int
	var newest time.Time
	if err == nil {
		res := st.Compact(s.Now(), s.Keep)
		pruned = res.Removed
		newest = st.Newest()
	}
	unlock()
	if err != nil {
		http.Error(w, "store failed", http.StatusInternalServerError)
		return
	}
	s.recordSnapshot(snap.Host, &snap, newest)
	s.Alerts.Kick()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"stored": true, "host": snap.Host, "time": snap.Time, "pruned": pruned})
}

// cleanJobs drops job records that cannot be right: no id, a finish time in the future, a negative duration.
func cleanJobs(in []jobs.Job, now time.Time) []jobs.Job {
	var out []jobs.Job
	for _, j := range in {
		if j.ID > 0 && j.DurationS >= 0 && !j.Time.IsZero() && !j.Time.After(now.Add(maxFutureSkew)) {
			out = append(out, j)
		}
	}
	return out
}

// Validate refuses what must never reach the store: an unknown schema, a host
// name that is not a plain directory name, a missing or future time.
func Validate(snap *scan.Snapshot, now time.Time) error {
	if snap.SchemaVersion < 1 || snap.SchemaVersion > scan.SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d (this server reads 1..%d)", snap.SchemaVersion, scan.SchemaVersion)
	}
	if !ValidHost(snap.Host) || snap.Host == "memo" {
		return fmt.Errorf("invalid host name")
	}
	if len(snap.Jobs) > MaxJobsPerSnapshot {
		return fmt.Errorf("too many jobs in one snapshot (%d, at most %d)", len(snap.Jobs), MaxJobsPerSnapshot)
	}
	if snap.Time.IsZero() || snap.Time.After(now.Add(maxFutureSkew)) {
		return fmt.Errorf("invalid snapshot time")
	}
	return nil
}

func (s *Server) isReservedDir(name string) bool {
	if name == "memo" {
		return true
	}
	if s.BuildCache != nil && filepath.Clean(filepath.Dir(s.BuildCache.Store.Dir)) == filepath.Clean(s.Data) &&
		filepath.Base(s.BuildCache.Store.Dir) == name {
		return true
	}
	return false
}

func (s *Server) hostNames() []string {
	entries, _ := os.ReadDir(s.Data)
	var hs []string
	for _, e := range entries {
		if e.IsDir() && ValidHost(e.Name()) && !s.isReservedDir(e.Name()) {
			hs = append(hs, e.Name())
		}
	}
	sort.Strings(hs)
	return hs
}

// loadedEntry is one host's read store and when its directory was last checked for a newer snapshot.
type loadedEntry struct {
	l       *insight.Loaded
	checked time.Time // wall clock
}

// recheck is how long a read store is trusted without listing its directory again. This server is the only
// writer and calls invalidate on every push, so the check only catches files changed behind its back.
const recheck = 30 * time.Second

// invalidate forgets what was read of host (a snapshot arrived, or its token changed).
func (s *Server) invalidate(host string) {
	s.mu.Lock()
	delete(s.cache, host)
	s.mu.Unlock()
	s.gen.Add(1)
}

// recordSnapshot updates the cached host history incrementally when possible so a live push costs O(1)
// instead of re-decompressing hundreds of historical snapshots from disk.
func (s *Server) recordSnapshot(host string, snap *scan.Snapshot, newest time.Time) {
	s.mu.Lock()
	e := s.cache[host]
	if e != nil {
		if next, ok := e.l.Append(snap, newest); ok {
			s.cache[host] = &loadedEntry{next, time.Now()}
			s.mu.Unlock()
			s.gen.Add(1)
			return
		}
		delete(s.cache, host)
	}
	s.mu.Unlock()
	s.gen.Add(1)
}

func (s *Server) lockLoad(name string) func() {
	s.loadLocksMu.Lock()
	if s.loadLocks == nil {
		s.loadLocks = map[string]*sync.Mutex{}
	}
	mu := s.loadLocks[name]
	if mu == nil {
		mu = &sync.Mutex{}
		s.loadLocks[name] = mu
	}
	s.loadLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// loaded returns the stored snapshots of one host, re-reading the store only when a newer snapshot arrived.
// A per-host lock prevents concurrent requests from stampeding insight.Read on a cold cache.
func (s *Server) loaded(name string) (*insight.Loaded, error) {
	if !ValidHost(name) {
		return nil, os.ErrNotExist
	}
	s.mu.Lock()
	e := s.cache[name]
	s.mu.Unlock()
	if e != nil && time.Since(e.checked) < recheck {
		return e.l, nil
	}
	unlock := s.lockLoad(name)
	defer unlock()
	s.mu.Lock()
	e = s.cache[name]
	s.mu.Unlock()
	if e != nil && time.Since(e.checked) < recheck {
		return e.l, nil
	}
	st := state.Store{Dir: filepath.Join(s.Data, name)}
	newest := st.Newest()
	if newest.IsZero() {
		return nil, os.ErrNotExist
	}
	l := (*insight.Loaded)(nil)
	if e != nil && e.l.Newest.Equal(newest) {
		l = e.l
	} else {
		var err error
		if l, err = insight.Read(st); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.cache[name] = &loadedEntry{l, time.Now()}
	s.mu.Unlock()
	return l, nil
}

// host returns the insight for one host.
func (s *Server) host(name string) (*insight.Host, error) {
	l, err := s.loaded(name)
	if err != nil {
		return nil, err
	}
	return l.HostWith(s.cfgFor(name), s.Now(), PlanTarget, s.growthFor(name)), nil
}

// fleetView is everything the fleet page and the alert rounds need, computed once per change: a push, a new
// fleet.yaml, news from GitLab, or a minute of the server's clock (ages and staleness move with it).
type fleetView struct {
	key     viewKey
	hosts   []*insight.Host
	missing []string
	topo    topo.View
	ci      []ci.HostData // each host's newest snapshot and recorded jobs, for the CI speed tables

	pipeOnce  sync.Once
	pipelines []ci.Pipeline // of the last ci.Window, newest first: built when first asked for
	changes   []ci.Change   // the same, put together by merge request or commit
	activity  []ci.ActivityHour

	// The answers that take no question, encoded when first asked for.
	jobsPage, insightsPage, queuePage, cachesPage, hostsPage uiPage
}

type jobsEntry struct {
	mod  time.Time
	size int64
	jobs []jobs.Job
}

// jobsOf is the server's record of one host's finished jobs (empty without one).
func (s *Server) jobsOf(host string) []jobs.Job {
	path := filepath.Join(s.Data, host, jobs.StoreFile)
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	e, ok := s.jobCache[host]
	s.mu.Unlock()
	if ok && e.mod.Equal(fi.ModTime()) && e.size == fi.Size() {
		return e.jobs
	}
	js, err := jobs.Store{Dir: filepath.Join(s.Data, host)}.Load()
	if err != nil {
		return nil
	}
	s.mu.Lock()
	if s.jobCache == nil {
		s.jobCache = map[string]jobsEntry{}
	}
	s.jobCache[host] = jobsEntry{fi.ModTime(), fi.Size(), js}
	s.mu.Unlock()
	return js
}

type viewKey struct {
	gen       uint64
	fl        *fleet.Fleet
	ferr      string
	gitlabRev uint64
	bucket    int64
}

const viewEvery = 60 // seconds of the server's clock a view is good for when nothing else changes

func (s *Server) viewKey() viewKey {
	fl, ferr := s.Fleet()
	return viewKey{s.gen.Load(), fl, ferr, s.GitLab.Rev(), s.Now().Unix() / viewEvery}
}

// cachedView is the last view, whether or not it is still good.
func (s *Server) cachedView() *fleetView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view
}

func (s *Server) current() *fleetView {
	if v := s.cachedView(); v != nil && v.key == s.viewKey() {
		return v
	}
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	old, key := s.cachedView(), s.viewKey()
	if old != nil && old.key == key {
		return old
	}
	v := &fleetView{key: key}
	if old != nil && old.key.sameHosts(key) { // only GitLab said something: that is no reason to plan every disk again
		v.hosts, v.missing, v.topo, v.ci = old.hosts, old.missing, old.topo, old.ci
		s.setView(v)
		return v
	}
	in := s.hostsIn() // every host read once; a host with no readable snapshot is missing
	have := map[string]bool{}
	for _, h := range in {
		have[h.Name] = true
	}
	links := topo.Join(in)
	states := topo.GuestStates(in, s.Now())
	for _, n := range s.hostNames() {
		if !have[n] {
			v.missing = append(v.missing, n)
			continue
		}
		l, err := s.loaded(n)
		if err != nil {
			v.missing = append(v.missing, n)
			continue
		}
		v.hosts = append(v.hosts, l.HostWith(s.cfgFor(n), s.Now(), PlanTarget, topo.Growths(n, links, states)))
		v.ci = append(v.ci, s.ciData(n, l.Cur))
	}
	v.topo = s.topology(in)
	s.setView(v)
	return v
}

func (s *Server) setView(v *fleetView) {
	s.mu.Lock()
	s.view = v
	s.mu.Unlock()
}

// sameHosts says two keys differ in nothing but what GitLab told.
func (k viewKey) sameHosts(other viewKey) bool {
	k.gitlabRev = other.gitlabRev
	return k == other
}

func (s *Server) all() (hosts []*insight.Host, missing []string) {
	v := s.current()
	return v.hosts, v.missing
}

// prewarmConfig is each host's configured pre-warm images (hosts without any are left out).
func (s *Server) prewarmConfig(names []string) map[string][]string {
	out := map[string][]string{}
	for _, n := range names {
		if imgs := s.cfgFor(n).Prewarm.Images; len(imgs) > 0 {
			out[n] = imgs
		}
	}
	return out
}

type HostSummary struct {
	Host        string          `json:"host"`
	Time        time.Time       `json:"time"`
	AgeSecs     int64           `json:"scan_age_seconds"`
	Partial     bool            `json:"partial"`
	Disks       []DiskSummary   `json:"disks"`
	Owners      []OwnerSummary  `json:"owners"`
	Alerts      []AlertOut      `json:"alerts"`
	LastCleanup *scan.LastApply `json:"last_cleanup"`
	Agent       *scan.Agent     `json:"agent,omitempty"`
	Auth        string          `json:"auth,omitempty"` // host-token | legacy-token | revoked
	NewHost     bool            `json:"new_host,omitempty"`
}

type DiskSummary struct {
	Mount         string   `json:"mount"`
	UsedPct       float64  `json:"used_pct"`
	Used          int64    `json:"used_bytes"`
	Free          int64    `json:"free_bytes"`
	Rate24h       *float64 `json:"bytes_per_day_24h"`
	Rate7d        *float64 `json:"bytes_per_day_7d"`
	DaysUntilFull *float64 `json:"days_until_full"`
}

type OwnerSummary struct {
	Owner    string   `json:"owner"`
	Total    int64    `json:"total_bytes"`
	Max      *int64   `json:"budget_bytes"`
	Over     int64    `json:"over_bytes"`
	PerDay7d *float64 `json:"bytes_per_day_7d"`
}

type AlertOut struct {
	Key     string `json:"key"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

func Summarize(h *insight.Host) HostSummary {
	hs := HostSummary{Host: h.Name, Time: h.Snap.Time, AgeSecs: int64(h.Age.Seconds()), Partial: h.Snap.Partial,
		Disks: []DiskSummary{}, Owners: []OwnerSummary{}, Alerts: []AlertOut{}, LastCleanup: h.Snap.LastApply, Agent: h.Snap.Agent}
	for _, d := range h.Disks {
		ds := DiskSummary{Mount: d.Disk.Mount, UsedPct: d.Disk.UsedPct(), Used: d.Disk.Used, Free: d.Disk.Free}
		if d.F.Has24h {
			v := d.F.Rate24h
			ds.Rate24h = &v
		}
		if d.F.Has7d {
			v := d.F.Rate7d
			ds.Rate7d = &v
		}
		if d.F.HasDaysFull {
			v := d.F.DaysFull
			ds.DaysUntilFull = &v
		}
		hs.Disks = append(hs.Disks, ds)
	}
	for _, o := range h.Owners {
		osum := OwnerSummary{Owner: o.Owner, Total: o.Total, Over: o.Over}
		if o.HasMax {
			v := o.Max
			osum.Max = &v
		}
		if o.HasRate {
			v := o.Rate7d
			osum.PerDay7d = &v
		}
		hs.Owners = append(hs.Owners, osum)
	}
	for _, a := range h.Alerts {
		hs.Alerts = append(hs.Alerts, AlertOut{a.Key, a.Level, a.Message})
	}
	return hs
}

func (s *Server) apiHosts(w http.ResponseWriter, r *http.Request) {
	hosts, _ := s.all()
	out := []HostSummary{}
	var names []string
	for _, h := range hosts {
		names = append(names, h.Name)
	}
	meta := s.meta(names)
	for _, h := range hosts {
		hs := Summarize(h)
		m := meta[h.Name]
		switch {
		case m.Revoked:
			hs.Auth = "revoked"
		case m.Legacy:
			hs.Auth = "legacy-token"
		case m.Joined:
			hs.Auth = "host-token"
		}
		hs.NewHost = m.NewHost
		out = append(out, hs)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ages := map[string]int64{} // since the server received each host's newest snapshot
	for _, n := range s.hostNames() {
		s.mu.Lock()
		e := s.cache[n]
		s.mu.Unlock()
		if e != nil && e.l != nil && e.l.Cur != nil {
			ages[n] = int64(s.Now().Sub(e.l.Cur.SeenAt()).Seconds())
			continue
		}
		if t := (state.Store{Dir: filepath.Join(s.Data, n)}).Newest(); !t.IsZero() {
			ages[n] = int64(s.Now().Sub(t).Seconds())
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": s.Version, "last_scan_age_seconds": ages})
}

func (s *Server) buildCacheStats() []buildcache.ProtoStats {
	if s.BuildCache == nil {
		return nil
	}
	return s.BuildCache.Store.Stats()
}
