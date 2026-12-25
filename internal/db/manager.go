package db

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

// EngineInfo says how to reach a running engine.
type EngineInfo struct {
	Image    string
	ImageID  string // content digest of the image: part of every template key
	Port     int
	Password string
	Bind     []string // addresses the port is published on (loopback, the docker bridge)
}

// Engine is the Postgres of one host. The real one is a container (engine_docker.go); tests use a fake.
type Engine interface {
	// Ensure starts the engine when it is not running and returns how to reach it.
	Ensure(ctx context.Context) (EngineInfo, error)
	// Rows lists every database of the engine with its size and silo comment.
	Rows(ctx context.Context) ([]Row, error)
	// Names is Rows without the sizes (Size is 0): measuring a database walks its files, and the lease path
	// needs only who exists and what the comments say.
	Names(ctx context.Context) ([]Row, error)
	CreateEmpty(ctx context.Context, name, comment string) error
	// CreateFromTemplate copies template into name (STRATEGY FILE_COPY) and sets the comment.
	CreateFromTemplate(ctx context.Context, name, template, comment string) error
	// Publish turns a finished build into a template: it ends the builder's sessions, renames from to to,
	// sets the comment, and marks it IS_TEMPLATE with connections off.
	Publish(ctx context.Context, from, to, comment string) error
	SetComment(ctx context.Context, name, comment string) error
	// Rename gives a database a new name and a new comment in one round trip (a spare becoming a lease).
	Rename(ctx context.Context, from, to, comment string) error
	// Drop removes a database whatever its flags, ending any session on it.
	Drop(ctx context.Context, name string) error
}

// Event is one lease: a hit (copy of an existing template) or a build (the migrations ran once).
type Event struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"` // hit | build
	Project string    `json:"project"`
	Key     string    `json:"key"`
	MS      int64     `json:"ms"`
	Waited  int64     `json:"waited_ms,omitempty"` // time spent behind another job's build of the same key
}

// Sink receives lease events and the status after every change. Both may be nil.
type Sink interface {
	Event(Event)
	Status(*scan.DBStatus)
}

// Settings are the limits of a Manager.
type Settings struct {
	Image        string
	TmpfsBytes   int64
	MaxTemplates int // 0 or less = no count limit, only RAM evicts
	MaxLeases    int
	DefaultTTL   time.Duration // default 2h
	MaxTTL       time.Duration // default 24h
	BuildTimeout time.Duration // how long a builder may take before its build is dropped, default 20m
	// Spares is how many ready copies a recently leased template keeps, so as many leases at once take milliseconds:
	// nil = DefaultSpares, 0 = none, and NoSpare = none whatever Spares says. SpareWindow is how long after its last
	// lease a template keeps them (default 24h).
	Spares      *int
	NoSpare     bool
	SpareWindow time.Duration
}

// DefaultSpares is how many spares a template keeps when Settings does not say.
const DefaultSpares = 2

func (s *Settings) spares() int {
	switch {
	case s.NoSpare:
		return 0
	case s.Spares == nil:
		return DefaultSpares
	}
	return max(0, *s.Spares)
}

func (s *Settings) fill() {
	if s.DefaultTTL <= 0 {
		s.DefaultTTL = 2 * time.Hour
	}
	if s.MaxTTL <= 0 {
		s.MaxTTL = 24 * time.Hour
	}
	if s.BuildTimeout <= 0 {
		s.BuildTimeout = 20 * time.Minute
	}
	if s.SpareWindow <= 0 {
		s.SpareWindow = 24 * time.Hour
	}
}

// Errors the daemon turns into answers.
var (
	ErrLeaseLimit   = errors.New("lease limit reached on this host")
	ErrUnknownBuild = errors.New("no such build (expired or already finished)")
)

type build struct {
	id       string
	key      string
	db       string
	req      LeaseRequest
	started  time.Time
	deadline time.Time
	done     chan struct{} // closed when the build ends, either way
	waited   time.Duration
}

// Manager decides leases, builds, TTLs and evictions over an Engine. Its own state is only what is in flight
// (builds, slots being created); templates and leases live in the engine with their metadata in the comment.
type Manager struct {
	Eng  Engine
	Set  Settings
	Sink Sink
	Now  func() time.Time
	Rand func() string // 6 hex chars

	mu        sync.Mutex
	builds    map[string]*build // by full key
	byID      map[string]*build
	reserved  map[string]bool // lease and spare names being created or taken in this process
	refilling map[string]bool // key12 of the templates whose spares are being made; true = leased from again meanwhile
	bg        sync.WaitGroup  // background work: refills and template bookkeeping

	kickc chan struct{} // coalesced "the status changed" signal; a goroutine writes it, never the request
	once  sync.Once
}

// NewManager fills the defaults.
func NewManager(e Engine, s Settings, sink Sink) *Manager {
	s.fill()
	return &Manager{Eng: e, Set: s, Sink: sink, Now: time.Now, Rand: randHex,
		builds: map[string]*build{}, byID: map[string]*build{}, reserved: map[string]bool{}, refilling: map[string]bool{}}
}

func randHex() string {
	b := make([]byte, 3)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// LeaseRequest is one `silo db lease`.
type LeaseRequest struct {
	Key     string        `json:"key"`
	Project string        `json:"project"`
	Holder  string        `json:"holder"` // CI job id
	TTL     time.Duration `json:"ttl"`
	N       int           `json:"n"` // databases to lease (--per-package), default 1
}

// Ticket tells the caller to build: run the migrations against DB, then call FinishBuild.
type Ticket struct {
	ID string `json:"id"`
	DB string `json:"db"`
}

// Lease is one throwaway database handed out.
type Lease struct {
	DB      string    `json:"db"`
	Expires time.Time `json:"expires"`
}

// LeaseResult is either a Ticket (the caller builds) or Leases.
type LeaseResult struct {
	Key      string  `json:"key"` // the template's full key: what the daemon made of the client's
	Ticket   *Ticket `json:"ticket,omitempty"`
	Leases   []Lease `json:"leases,omitempty"`
	Hit      bool    `json:"hit"`
	WaitedMS int64   `json:"waited_ms,omitempty"`
	CopyMS   int64   `json:"copy_ms,omitempty"` // time the engine took to copy the template(s) or rename the spare(s)
	Spare    bool    `json:"spare,omitempty"`   // the first lease was a ready spare
	BuildMS  int64   `json:"build_ms,omitempty"`
}

func (r *LeaseRequest) normalize(s Settings) error {
	if len(r.Key) < 12 {
		return errors.New("key is too short")
	}
	if r.N <= 0 {
		r.N = 1
	}
	if r.N > 64 {
		return errors.New("--per-package is at most 64")
	}
	if r.TTL <= 0 {
		r.TTL = s.DefaultTTL
	}
	if r.TTL > s.MaxTTL {
		r.TTL = s.MaxTTL
	}
	return nil
}

// Lease hands out N databases that are copies of the template of req.Key. When there is no template it
// returns a Ticket for the first caller; every other caller of the same key waits for that build (a failed
// build hands the ticket to the next one) instead of building too.
func (m *Manager) Lease(ctx context.Context, req LeaseRequest) (LeaseResult, error) {
	if err := req.normalize(m.Set); err != nil {
		return LeaseResult{}, err
	}
	var waited time.Duration
	for {
		m.mu.Lock()
		if b := m.builds[req.Key]; b != nil {
			done := b.done
			m.mu.Unlock()
			t0 := m.Now()
			select {
			case <-done:
				waited += m.Now().Sub(t0)
				continue
			case <-ctx.Done():
				return LeaseResult{}, ctx.Err()
			}
		}
		rows, err := m.Eng.Names(ctx)
		if err != nil {
			m.mu.Unlock()
			return LeaseResult{}, err
		}
		if hasTemplate(rows, TemplateName(req.Key)) {
			res, err := m.leaseFromTemplate(ctx, req, 0, rows) // takes over the lock
			res.WaitedMS = waited.Milliseconds()
			if err == nil {
				m.event(Event{Time: m.Now(), Kind: "hit", Project: req.Project, Key: Key12(req.Key), MS: res.CopyMS, Waited: res.WaitedMS})
			}
			return res, err
		}
		// no template, no build: this caller builds. Room first: a new template needs RAM.
		b := &build{id: m.Rand() + m.Rand(), key: req.Key, req: req, started: m.Now(), done: make(chan struct{}), waited: waited}
		b.db = BuildName(req.Key, m.Rand())
		b.deadline = b.started.Add(m.Set.BuildTimeout)
		m.builds[req.Key], m.byID[b.id] = b, b
		m.mu.Unlock()
		m.makeRoom(ctx)
		meta := Meta{Kind: "build", Key: req.Key, Project: req.Project, Holder: req.Holder, Created: m.Now()}
		if err := m.Eng.CreateEmpty(ctx, b.db, meta.comment()); err != nil {
			m.endBuild(b)
			return LeaseResult{}, err
		}
		return LeaseResult{Key: req.Key, Ticket: &Ticket{ID: b.id, DB: b.db}, WaitedMS: waited.Milliseconds()}, nil
	}
}

// FinishBuild closes a build. ok: the scratch database becomes the template and the caller gets its leases.
// Not ok: the scratch database is dropped and no template exists.
func (m *Manager) FinishBuild(ctx context.Context, id string, ok bool, buildMS int64) (LeaseResult, error) {
	m.mu.Lock()
	b := m.byID[id]
	m.mu.Unlock()
	if b == nil {
		return LeaseResult{}, ErrUnknownBuild
	}
	defer m.endBuild(b)
	if !ok {
		err := m.Eng.Drop(ctx, b.db)
		m.changed(ctx)
		return LeaseResult{}, err
	}
	now := m.Now()
	tpl := Meta{Kind: "template", Key: b.key, Project: b.req.Project, Created: now, BuildMS: buildMS}
	if err := m.Eng.Publish(ctx, b.db, TemplateName(b.key), tpl.comment()); err != nil {
		m.Eng.Drop(ctx, b.db)
		return LeaseResult{}, fmt.Errorf("publishing the template: %w", err)
	}
	m.mu.Lock()
	rows, err := m.Eng.Names(ctx)
	if err != nil {
		m.mu.Unlock()
		return LeaseResult{}, err
	}
	res, err := m.leaseFromTemplate(ctx, b.req, buildMS, rows) // takes over the lock
	res.BuildMS, res.WaitedMS = buildMS, b.waited.Milliseconds()
	if err == nil {
		m.event(Event{Time: m.Now(), Kind: "build", Project: b.req.Project, Key: Key12(b.key), MS: buildMS, Waited: res.WaitedMS})
	}
	return res, err
}

func (m *Manager) endBuild(b *build) {
	m.mu.Lock()
	if m.builds[b.key] == b {
		delete(m.builds, b.key)
	}
	delete(m.byID, b.id)
	m.mu.Unlock()
	select {
	case <-b.done:
	default:
		close(b.done)
	}
}

func hasTemplate(rows []Row, name string) bool {
	for _, r := range rows {
		if r.Name == name && r.IsTemplate {
			return true
		}
	}
	return false
}

// leaseFromTemplate hands out req.N databases in the lowest free slots: from the key's ready spares as far as
// there are any (a rename, milliseconds), the rest as copies of the template. It is called with m.mu held and
// rows (without sizes) read under that same hold, and it releases the lock itself once the names are reserved: a
// snapshot taken outside the lock can miss a slot another lease finished creating a moment ago and hand out the
// same name twice.
func (m *Manager) leaseFromTemplate(ctx context.Context, req LeaseRequest, buildMS int64, rows []Row) (LeaseResult, error) {
	live, spares := 0, 0
	exists := map[string]bool{}
	var own, others []string // ready spares, not being made or taken: this key's, and the other templates'
	k12 := Key12(req.Key)
	for _, r := range rows {
		if Ours(r.Name) {
			exists[r.Name] = true
		}
		if r.Meta == nil {
			continue
		}
		switch r.Meta.Kind {
		case "lease":
			live++
		case "spare":
			spares++
			switch {
			case m.reserved[r.Name]:
			case KeyOf(r.Name) == k12:
				own = append(own, r.Name)
			default:
				others = append(others, r.Name)
			}
		}
	}
	take := own[:min(len(own), req.N)]
	others = append(others, own[len(take):]...) // last: this key's are the likeliest to be asked for next
	need := req.N - len(take)                   // the spares taken are already counted
	pending := len(m.reserved) - countIn(m.reserved, exists)
	if m.Set.MaxLeases > 0 && live+spares+pending+need > m.Set.MaxLeases {
		// spares go first: they are a guess, a lease is a job waiting
		for _, name := range others {
			if live+spares+pending+need <= m.Set.MaxLeases {
				break
			}
			if m.Eng.Drop(ctx, name) == nil {
				spares--
			}
		}
		if live+spares+pending+need > m.Set.MaxLeases {
			m.mu.Unlock()
			return LeaseResult{}, ErrLeaseLimit
		}
	}
	var names []string
	for n := 0; len(names) < req.N; n++ {
		name := LeaseName(req.Key, n)
		if exists[name] || m.reserved[name] {
			continue
		}
		m.reserved[name] = true
		names = append(names, name)
	}
	for _, n := range take {
		m.reserved[n] = true
	}
	m.mu.Unlock()
	release := sync.OnceFunc(func() { // once: the refill may reserve a spare's name again right after
		m.mu.Lock()
		for _, n := range names {
			delete(m.reserved, n)
		}
		for _, n := range take {
			delete(m.reserved, n)
		}
		m.mu.Unlock()
	})
	defer release()

	now := m.Now()
	t0 := time.Now()
	res := LeaseResult{Key: req.Key, Hit: buildMS == 0}
	var made []string // names created so far, dropped again when a later one fails
	for i, name := range names {
		meta := Meta{Kind: "lease", Key: req.Key, Project: req.Project, Holder: req.Holder, Created: now, Expires: now.Add(req.TTL)}
		if i < len(take) {
			if err := m.Eng.Rename(ctx, take[i], name, meta.comment()); err == nil {
				res.Spare = res.Spare || i == 0
				made = append(made, name)
				res.Leases = append(res.Leases, Lease{DB: name, Expires: meta.Expires})
				continue
			}
			// the spare could not be taken (gone, or someone is connected): copy as without one
		}
		if err := m.Eng.CreateFromTemplate(ctx, name, TemplateName(req.Key), meta.comment()); err != nil {
			for _, done := range made {
				m.Eng.Drop(ctx, done)
			}
			return LeaseResult{}, err
		}
		made = append(made, name)
		res.Leases = append(res.Leases, Lease{DB: name, Expires: meta.Expires})
	}
	res.CopyMS = time.Since(t0).Milliseconds()
	release() // before the refill, which counts reserved names as databases still being made
	m.changed(ctx)
	m.afterLease(req, rows, now)
	return res, nil
}

// afterLease is the work a lease does not wait for: the template remembers its use (the page and the ranking
// read it) and the key's spares are made up again.
func (m *Manager) afterLease(req LeaseRequest, rows []Row, now time.Time) {
	var tpl *Meta
	for _, r := range rows {
		if r.Name == TemplateName(req.Key) && r.Meta != nil {
			t := *r.Meta
			t.LastLease, t.Leases = now, t.Leases+req.N
			tpl = &t
		}
	}
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if tpl != nil {
			m.Eng.SetComment(ctx, TemplateName(req.Key), tpl.comment()) // best effort
		}
		m.refill(ctx, req.Key, req.Project)
	}()
}

// WaitIdle blocks until the background work of finished leases is done (tests, shutdown).
func (m *Manager) WaitIdle() { m.bg.Wait() }

// refill makes the key's spares up to the number in the settings, one after the other, as long as makeSpare finds
// room. One refill at a time per template: a lease that ends meanwhile only marks that it took one, and the
// running refill looks again before it ends.
func (m *Manager) refill(ctx context.Context, key, project string) {
	if m.Set.spares() == 0 {
		return
	}
	k12 := Key12(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, running := m.refilling[k12]; running {
		m.refilling[k12] = true
		return
	}
	defer delete(m.refilling, k12)
	for again := true; again; again = m.refilling[k12] {
		m.refilling[k12] = false
		m.mu.Unlock()
		for m.makeSpare(ctx, key, project) {
		}
		m.mu.Lock()
	}
}

// makeSpare makes one more spare of the key and reports whether it did. It does not when the key has enough, when
// its template was not leased within SpareWindow, when max_leases is reached (a spare counts as a lease), or when the
// copy would take the tmpfs above its high-water mark.
func (m *Manager) makeSpare(ctx context.Context, key, project string) bool {
	sized, err := m.Eng.Rows(ctx) // before the lock: measuring takes a while
	if err != nil {
		return false
	}
	var tpl *Row
	var used int64
	size := map[string]int64{}
	for i, r := range sized {
		if !Ours(r.Name) {
			continue
		}
		size[r.Name] = r.Size
		used += r.Size
		if r.Meta != nil && r.Meta.Kind == "template" && r.Name == TemplateName(key) {
			tpl = &sized[i]
		}
	}
	if tpl == nil || !tpl.IsTemplate {
		return false
	}
	now := m.Now()
	last := tpl.Meta.LastLease
	if last.IsZero() {
		last = tpl.Meta.Created
	}
	if now.Sub(last) > m.Set.SpareWindow {
		return false
	}

	// Who exists is read again under the lock, as a lease does, so that refills of several templates at once do not
	// each count the same free place as theirs.
	m.mu.Lock()
	rows, err := m.Eng.Names(ctx)
	if err != nil {
		m.mu.Unlock()
		return false
	}
	live, spares, ready := 0, 0, 0
	exists := map[string]bool{}
	for _, r := range rows {
		if !Ours(r.Name) {
			continue
		}
		exists[r.Name] = true
		if r.Meta == nil {
			continue
		}
		switch r.Meta.Kind {
		case "lease":
			live++
		case "spare":
			spares++
			if KeyOf(r.Name) == Key12(key) && !m.reserved[r.Name] { // a reserved one is being taken by a lease
				ready++
			}
		}
	}
	// A copy that was not there to be measured, or is still being made, will take what its template takes.
	unmeasured := maps.Clone(m.reserved)
	maps.Copy(unmeasured, exists)
	for name := range unmeasured {
		if _, ok := size[name]; !ok {
			used += size[TemplateName(KeyOf(name))]
		}
	}
	pending := len(m.reserved) - countIn(m.reserved, exists)
	if ready >= m.Set.spares() ||
		m.Set.MaxLeases > 0 && live+spares+pending+1 > m.Set.MaxLeases ||
		m.Set.TmpfsBytes > 0 && float64(used+tpl.Size) > HighWater*float64(m.Set.TmpfsBytes) {
		m.mu.Unlock()
		return false
	}
	n := 0
	for exists[SpareName(key, n)] || m.reserved[SpareName(key, n)] {
		n++
	}
	name := SpareName(key, n)
	m.reserved[name] = true
	m.mu.Unlock()
	meta := Meta{Kind: "spare", Key: key, Project: project, Created: now}
	err = m.Eng.CreateFromTemplate(ctx, name, TemplateName(key), meta.comment())
	m.mu.Lock()
	delete(m.reserved, name)
	m.mu.Unlock()
	if err != nil {
		return false
	}
	m.changed(ctx)
	return true
}

func countIn(res map[string]bool, exists map[string]bool) int {
	n := 0
	for k := range res {
		if exists[k] {
			n++
		}
	}
	return n
}

// Release drops leases: the named ones (when holder is set they must be that holder's), or all of a holder's.
// It returns how many were dropped. Naming something that is gone is not an error: release is idempotent.
func (m *Manager) Release(ctx context.Context, names []string, holder string) (int, error) {
	if len(names) == 0 && holder == "" {
		return 0, errors.New("release needs lease names or a holder")
	}
	rows, err := m.Eng.Rows(ctx)
	if err != nil {
		return 0, err
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	n := 0
	var errs []error
	for _, r := range rows {
		if r.Meta == nil || r.Meta.Kind != "lease" {
			continue
		}
		if len(names) > 0 && !want[r.Name] {
			continue
		}
		if len(names) == 0 && r.Meta.Holder != holder {
			continue
		}
		if len(names) > 0 && holder != "" && r.Meta.Holder != "" && r.Meta.Holder != holder {
			continue
		}
		if err := m.Eng.Drop(ctx, r.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	m.changed(ctx)
	return n, errors.Join(errs...)
}

// SweepReport is what one sweep did.
type SweepReport struct {
	ExpiredLeases   []string `json:"expired_leases,omitempty"`
	EvictedTemplate []string `json:"evicted_templates,omitempty"`
	ExpiredBuilds   []string `json:"expired_builds,omitempty"`
	DroppedSpares   []string `json:"dropped_spares,omitempty"`
	Orphans         []string `json:"orphans,omitempty"`
}

// Sweep drops leases past their TTL, builds past their deadline, our databases that nothing owns
// (a scratch database of a build that is no longer in flight), and the templates ChooseEvictions names.
func (m *Manager) Sweep(ctx context.Context) (SweepReport, error) {
	var rep SweepReport
	now := m.Now()
	m.mu.Lock()
	var expired []*build
	for _, b := range m.builds {
		if !now.Before(b.deadline) {
			expired = append(expired, b)
		}
	}
	inflight := map[string]bool{}
	for _, b := range m.builds {
		inflight[b.db] = true
	}
	m.mu.Unlock()
	var errs []error
	for _, b := range expired {
		if err := m.Eng.Drop(ctx, b.db); err != nil {
			errs = append(errs, err)
		}
		rep.ExpiredBuilds = append(rep.ExpiredBuilds, b.db)
		m.endBuild(b)
	}
	rows, err := m.Eng.Rows(ctx)
	if err != nil {
		return rep, errors.Join(append(errs, err)...)
	}
	for _, name := range ExpiredLeases(rows, now) {
		if err := m.Eng.Drop(ctx, name); err != nil {
			errs = append(errs, err)
			continue
		}
		rep.ExpiredLeases = append(rep.ExpiredLeases, name)
	}
	for _, r := range rows {
		// A scratch database of a build the daemon no longer has (a build is registered before its database
		// is created and unregistered after it is dropped, so an in-flight one is always in inflight).
		if strings.HasPrefix(r.Name, prefixBuild) && Ours(r.Name) && !inflight[r.Name] {
			if err := m.Eng.Drop(ctx, r.Name); err == nil {
				rep.Orphans = append(rep.Orphans, r.Name)
			}
		}
	}
	rep.DroppedSpares = m.staleSpares(ctx, rows, now)
	rep.EvictedTemplate = m.evict(ctx, rows, append(append([]string(nil), rep.ExpiredLeases...), rep.DroppedSpares...))
	m.changed(ctx)
	return rep, errors.Join(errs...)
}

// staleSpares drops the spares nobody will take: the template is gone, it was last leased (or built) more than
// SpareWindow ago, or it has more of them than the settings ask for (a daemon restarted with fewer).
func (m *Manager) staleSpares(ctx context.Context, rows []Row, now time.Time) []string {
	tpl := map[string]*Meta{}
	for _, r := range rows {
		if r.Meta != nil && r.Meta.Kind == "template" {
			tpl[KeyOf(r.Name)] = r.Meta
		}
	}
	var gone []string
	kept := map[string]int{}
	for _, r := range rows {
		if r.Meta == nil || r.Meta.Kind != "spare" || !Ours(r.Name) {
			continue
		}
		m.mu.Lock()
		busy := m.reserved[r.Name]
		m.mu.Unlock()
		if busy {
			continue
		}
		t := tpl[KeyOf(r.Name)]
		stale := t == nil
		if t != nil {
			last := t.LastLease
			if last.IsZero() {
				last = t.Created
			}
			stale = now.Sub(last) > m.Set.SpareWindow
		}
		if !stale && kept[KeyOf(r.Name)] < m.Set.spares() {
			kept[KeyOf(r.Name)]++
			continue
		}
		if m.Eng.Drop(ctx, r.Name) == nil {
			gone = append(gone, r.Name)
		}
	}
	return gone
}

// Recover runs once when the daemon starts, before it serves: nothing is in flight, so every scratch database
// of a build and every lease database without a readable comment (the daemon died between creating it and
// commenting it) is garbage.
func (m *Manager) Recover(ctx context.Context) ([]string, error) {
	rows, err := m.Eng.Rows(ctx)
	if err != nil {
		return nil, err
	}
	var gone []string
	var errs []error
	for _, r := range rows {
		if !Ours(r.Name) || r.IsTemplate {
			continue
		}
		if strings.HasPrefix(r.Name, prefixBuild) || ((strings.HasPrefix(r.Name, prefixLease) || strings.HasPrefix(r.Name, prefixSpare)) && r.Meta == nil) {
			if err := m.Eng.Drop(ctx, r.Name); err != nil {
				errs = append(errs, err)
				continue
			}
			gone = append(gone, r.Name)
		}
	}
	m.changed(ctx)
	return gone, errors.Join(errs...)
}

// makeRoom evicts templates when RAM is above the high-water mark, before a build adds a new one.
func (m *Manager) makeRoom(ctx context.Context) {
	rows, err := m.Eng.Rows(ctx)
	if err != nil {
		return
	}
	m.evict(ctx, rows, nil)
}

func (m *Manager) evict(ctx context.Context, rows []Row, gone []string) []string {
	skip := map[string]bool{}
	for _, g := range gone {
		skip[g] = true
	}
	var tpls []Row
	var spareRows []Row
	var used int64
	for _, r := range rows {
		if skip[r.Name] {
			continue
		}
		if Ours(r.Name) {
			used += r.Size
		}
		if r.Meta != nil && r.Meta.Kind == "template" {
			tpls = append(tpls, r)
		}
		if r.Meta != nil && r.Meta.Kind == "spare" {
			spareRows = append(spareRows, r)
		}
	}
	dropSpare := func(r Row) bool {
		m.mu.Lock()
		busy := m.reserved[r.Name]
		m.mu.Unlock()
		if busy || m.Eng.Drop(ctx, r.Name) != nil {
			return false
		}
		used -= r.Size
		return true
	}
	// A spare is a guess and costs what a lease costs: under RAM pressure they go before any template.
	if m.Set.TmpfsBytes > 0 && float64(used) > HighWater*float64(m.Set.TmpfsBytes) {
		var left []Row
		for _, r := range spareRows {
			if !dropSpare(r) {
				left = append(left, r)
			}
		}
		spareRows = left
	}
	names := ChooseEvictions(EvictInput{Templates: tpls, RAMCap: m.Set.TmpfsBytes, RAMUsed: used, MaxTemplates: m.Set.MaxTemplates, Now: m.Now(), Protect: DefaultProtect})
	var done []string
	for _, n := range names {
		if err := m.Eng.Drop(ctx, n); err == nil {
			done = append(done, n)
			for _, r := range spareRows { // a spare of an evicted template has nothing to be a copy of
				if KeyOf(r.Name) == KeyOf(n) {
					dropSpare(r)
				}
			}
		}
	}
	return done
}

func (m *Manager) event(e Event) {
	if m.Sink != nil {
		m.Sink.Event(e)
	}
}

// changed asks for the status of the page to be rewritten. The write happens in the background and several
// changes in a row make one write, so a lease does not wait for it.
func (m *Manager) changed(ctx context.Context) {
	if m.Sink == nil {
		return
	}
	m.once.Do(func() {
		m.kickc = make(chan struct{}, 1)
		go func() {
			for range m.kickc {
				m.Sink.Status(m.Status(context.Background(), nil))
			}
		}()
	})
	select {
	case m.kickc <- struct{}{}:
	default:
	}
}

// Status is the host's engine as the page shows it. events (the last 7 days) fill the hit rate; nil leaves it empty.
func (m *Manager) Status(ctx context.Context, events []Event) *scan.DBStatus {
	st := &scan.DBStatus{Time: m.Now().UTC(), Engine: m.Set.Image, TmpfsCap: m.Set.TmpfsBytes, MaxTemplates: m.Set.MaxTemplates, MaxLeases: m.Set.MaxLeases,
		Templates: []scan.DBTemplate{}, Leases: []scan.DBLease{}}
	rows, err := m.Eng.Rows(ctx)
	if err != nil {
		st.Note = "engine: " + err.Error()
		return st
	}
	st.Running = true
	for _, r := range rows {
		if !Ours(r.Name) {
			continue
		}
		st.Used += r.Size
		if r.Meta == nil {
			continue
		}
		switch r.Meta.Kind {
		case "template":
			st.Templates = append(st.Templates, scan.DBTemplate{Name: r.Name, Key: KeyOf(r.Name), Project: r.Meta.Project, Size: r.Size,
				BuiltAt: r.Meta.Created, BuildMS: r.Meta.BuildMS, LastLease: r.Meta.LastLease, Leases: r.Meta.Leases})
		case "lease":
			st.Leases = append(st.Leases, scan.DBLease{Name: r.Name, Key: KeyOf(r.Name), Project: r.Meta.Project, Holder: r.Meta.Holder,
				Created: r.Meta.Created, Expires: r.Meta.Expires, Size: r.Size})
		}
	}
	sort.Slice(st.Templates, func(i, j int) bool { return st.Templates[i].Name < st.Templates[j].Name })
	sort.Slice(st.Leases, func(i, j int) bool { return st.Leases[i].Name < st.Leases[j].Name })
	st.Hits, st.Builds, st.Projects = Summarize(events)
	return st
}

// Summarize counts hits and builds, in total and per project.
func Summarize(events []Event) (hits, builds int, projects []scan.DBProject) {
	type acc struct {
		h, b     int
		hms, bms int64
	}
	by := map[string]*acc{}
	for _, e := range events {
		a := by[e.Project]
		if a == nil {
			a = &acc{}
			by[e.Project] = a
		}
		switch e.Kind {
		case "hit":
			hits++
			a.h++
			a.hms += e.MS
		case "build":
			builds++
			a.b++
			a.bms += e.MS
		}
	}
	for p, a := range by {
		dp := scan.DBProject{Project: p, Hits: a.h, Builds: a.b}
		if a.h > 0 {
			dp.HitAvgMS = float64(a.hms) / float64(a.h)
		}
		if a.b > 0 {
			dp.BuildAvgMS = float64(a.bms) / float64(a.b)
		}
		projects = append(projects, dp)
	}
	sort.Slice(projects, func(i, j int) bool {
		if ti, tj := projects[i].Hits+projects[i].Builds, projects[j].Hits+projects[j].Builds; ti != tj {
			return ti > tj
		}
		return projects[i].Project < projects[j].Project
	})
	return
}
