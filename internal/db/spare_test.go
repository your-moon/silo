package db

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

// withSpares keeps one spare per template: the rules are the same for any number. The tests of more are at the end.
func withSpares(s *Settings) { nSpares(1)(s) }

func nSpares(n int) func(*Settings) { return func(s *Settings) { s.NoSpare, s.Spares = false, &n } }

func spareNames(f *fakeEngine) []string {
	var out []string
	for n := range f.names() {
		if strings.HasPrefix(n, prefixSpare) {
			out = append(out, n)
		}
	}
	return out
}

func TestSpareIsMadeAfterALeaseAndTakenByTheNext(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if got := spareNames(f); len(got) != 1 || got[0] != SpareName(testKey, 0) {
		t.Fatalf("after the build there must be exactly one spare, got %v", got)
	}
	copies := f.nCopies() // 1 lease + 1 spare
	res, err := m.Lease(ctx, leaseReq("b"))
	if err != nil || !res.Spare || f.nRenames() != 1 || res.Leases[0].DB != LeaseName(testKey, 1) {
		t.Fatalf("second lease must be the spare renamed into slot 1: %+v %v renames=%d", res, err, f.nRenames())
	}
	m.WaitIdle()
	if meta := f.rows[LeaseName(testKey, 1)].Meta; meta == nil || meta.Kind != "lease" || meta.Holder != "job-b" || meta.Expires.IsZero() {
		t.Fatalf("the renamed spare must carry the new lease's comment: %+v", meta)
	}
	m.WaitIdle()
	if got := spareNames(f); len(got) != 1 {
		t.Fatalf("the spare is refilled in the background: %v", got)
	}
	if got := f.nCopies() - copies; got != 1 { // the refill only: taking the spare copied nothing
		t.Fatalf("one copy expected (the refill), got %d", got)
	}
}

func TestSpareAtMostOnePerTemplate(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Lease(ctx, LeaseRequest{Key: testKey, Project: "p", Holder: "h" + string(rune('a'+i))}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	m.WaitIdle()
	if got := spareNames(f); len(got) > 1 {
		t.Fatalf("%d spares for one template: %v", len(got), got)
	}
	for i := 0; i < 3; i++ { // asking again when one is there makes nothing
		m.refill(ctx, testKey, "p")
	}
	if got := spareNames(f); len(got) > 1 {
		t.Fatalf("refill made a second spare: %v", got)
	}
	seen := map[string]bool{}
	for n := range f.names() {
		if strings.HasPrefix(n, prefixLease) {
			seen[n] = true
		}
	}
	if len(seen) != 7 {
		t.Fatalf("want 7 distinct leases, got %d", len(seen))
	}
}

func TestSpareOnlyForTemplatesLeasedInTheLast24h(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if len(spareNames(f)) != 1 {
		t.Fatal("no spare after a lease")
	}
	c.Add(25 * time.Hour) // nobody leased since
	rep, err := m.Sweep(ctx)
	if err != nil || len(rep.DroppedSpares) != 1 {
		t.Fatalf("sweep must drop the idle template's spare: %+v %v", rep, err)
	}
	if len(spareNames(f)) != 0 {
		t.Fatal("spare still there")
	}
	m.refill(ctx, testKey, "p") // a refill for a template idle 25h is refused too
	if len(spareNames(f)) != 0 {
		t.Fatal("a spare was made for a template idle for 25h")
	}
	// a lease wakes it up again: copy now, spare behind it
	if res, err := m.Lease(ctx, leaseReq("b")); err != nil || res.Spare {
		t.Fatalf("%+v %v", res, err)
	}
	m.WaitIdle()
	if len(spareNames(f)) != 1 {
		t.Fatal("no spare after the template was leased again")
	}
}

func TestSpareCountsAgainstMaxLeasesAndGivesWayToLeases(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.NoSpare = false; s.MaxLeases = 3 })
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a")) // 1 lease; refill: 1+0+1 <= 3 -> spare
	m.WaitIdle()
	if _, err := m.Lease(ctx, leaseReq("b")); err != nil { // takes the spare: 2 leases; refill makes 3 in all
		t.Fatal(err)
	}
	m.WaitIdle()
	if len(spareNames(f)) != 1 {
		t.Fatalf("room for a spare (2 leases + 1 spare = 3): %v", spareNames(f))
	}
	if _, err := m.Lease(ctx, leaseReq("c")); err != nil { // takes the spare: 3 leases; no room to refill
		t.Fatal(err)
	}
	m.WaitIdle()
	if got := spareNames(f); len(got) != 0 {
		t.Fatalf("3 leases fill max_leases: no spare may be made, got %v", got)
	}
	if _, err := m.Lease(ctx, leaseReq("d")); !errors.Is(err, ErrLeaseLimit) {
		t.Fatalf("want the lease limit, got %v", err)
	}
}

func TestLeaseDropsAnotherTemplatesSpareToMakeRoom(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.NoSpare = false; s.MaxLeases = 2 })
	ctx := context.Background()
	other := Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "other"})
	mustBuild(t, m, LeaseRequest{Key: other, Project: "o", Holder: "job-o"})
	m.WaitIdle()
	if _, err := m.Release(ctx, nil, "job-o"); err != nil {
		t.Fatal(err)
	}
	m.WaitIdle()
	if len(spareNames(f)) < 1 {
		t.Fatal("the other template should hold a spare")
	}
	mustBuild(t, m, leaseReq("a")) // 1 lease + the other's spare = 2
	m.WaitIdle()
	res, err := m.Lease(ctx, leaseReq("b")) // needs room for a 2nd lease: the other's spare goes
	if err != nil {
		t.Fatalf("a spare must never make a real lease fail: %v", err)
	}
	if len(res.Leases) != 1 {
		t.Fatal(res)
	}
	for _, n := range spareNames(f) {
		if KeyOf(n) == Key12(other) {
			t.Fatalf("the other template's spare survived: %v", spareNames(f))
		}
	}
}

func TestSpareCountsAgainstTheRAMMark(t *testing.T) {
	f, c := newFake(), newClock()
	// 10 MiB per database: template + lease = 20 MiB; a spare would make 30 MiB, above 90% of 32 MiB
	m := newMgr(f, c, func(s *Settings) { s.NoSpare = false; s.TmpfsBytes = 32 << 20 })
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if got := spareNames(f); len(got) != 0 {
		t.Fatalf("a spare above the high-water mark: %v", got)
	}
}

func TestRAMPressureDropsSparesBeforeTemplates(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { withSpares(s); s.TmpfsBytes = 100 << 20 })
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a")) // template + lease + spare = 30 MiB
	m.WaitIdle()
	if len(spareNames(f)) != 1 {
		t.Fatal("no spare")
	}
	f.size = 40 << 20 // a big database arrives: 30 + 60 = 90+ MiB of 100
	f.CreateEmpty(ctx, BuildName(testKey, "aaaaaa"), Meta{Kind: "build", Key: testKey}.comment())
	f.mu.Lock()
	f.rows[BuildName(testKey, "aaaaaa")].Size = 62 << 20
	f.mu.Unlock()
	c.Add(10 * time.Minute) // past the template's protection
	rows, _ := f.Rows(ctx)
	got := m.evict(ctx, rows, nil)
	if len(got) != 0 {
		t.Fatalf("the spare is enough to relieve the pressure; the template must stay: %v", got)
	}
	if len(spareNames(f)) != 0 {
		t.Fatal("the spare was kept under RAM pressure")
	}
}

func TestEvictingATemplateDropsItsSpare(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.NoSpare = false; s.MaxTemplates = 1 })
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	other := Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "other"})
	c.Add(time.Hour)
	mustBuild(t, m, LeaseRequest{Key: other, Project: "o", Holder: "job-o"})
	m.WaitIdle()
	c.Add(time.Hour)
	rep, err := m.Sweep(ctx)
	if err != nil || len(rep.EvictedTemplate) != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	for _, n := range spareNames(f) {
		if KeyOf(n) == KeyOf(rep.EvictedTemplate[0]) {
			t.Fatalf("a spare of the evicted template %s survived", rep.EvictedTemplate[0])
		}
	}
}

// A restarted daemon has no memory: it finds the spares in the database comments.
func TestSpareSurvivesADaemonRestart(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	m2 := newMgr(f, c, withSpares) // same engine, new process
	if gone, err := m2.Recover(context.Background()); err != nil || len(gone) != 0 {
		t.Fatalf("recover must keep a spare with a comment: %v %v", gone, err)
	}
	res, err := m2.Lease(context.Background(), leaseReq("b"))
	if err != nil || !res.Spare {
		t.Fatalf("the new daemon must take the old one's spare: %+v %v", res, err)
	}
	// a spare whose comment never got written (daemon died between CREATE and COMMENT) is garbage
	f.CreateEmpty(context.Background(), SpareName(testKey, 5), "")
	f.mu.Lock()
	f.rows[SpareName(testKey, 5)].Meta = nil
	f.mu.Unlock()
	if gone, _ := m2.Recover(context.Background()); len(gone) != 1 || gone[0] != SpareName(testKey, 5) {
		t.Fatalf("recover: %v", gone)
	}
}

func TestSpareThatCannotBeTakenFallsBackToACopy(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	f.failRename = errors.New("database is being accessed by other users")
	res, err := m.Lease(context.Background(), leaseReq("b"))
	if err != nil || res.Spare || len(res.Leases) != 1 {
		t.Fatalf("a failed rename must fall back to the copy: %+v %v", res, err)
	}
}

func TestNoSpareSwitch(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil) // NoSpare: true
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if len(spareNames(f)) != 0 {
		t.Fatal("NoSpare still made a spare")
	}
}

func TestLeasePathAsksTheEngineOnce(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	f.mu.Lock()
	f.namesCalls = 0
	f.mu.Unlock()
	if _, err := m.Lease(context.Background(), leaseReq("b")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.namesCalls != 1 {
		t.Fatalf("a hit read the engine's database list %d times, want 1", f.namesCalls)
	}
}

func TestFullKeyBindsTheImageAndTheClientKey(t *testing.T) {
	ck := Key(KeyInputs{Engine: "postgres", Migrate: "up", Files: []memo.FileID{{Path: "m/1.sql", ID: "g:1"}}})
	a, b := FullKey(ck, "sha256:a"), FullKey(ck, "sha256:b")
	if a == b {
		t.Error("another image must be another template")
	}
	if FullKey(ck, "sha256:a") != a {
		t.Error("not deterministic")
	}
	if FullKey(ck+"x", "sha256:a") == a {
		t.Error("another client key must be another template")
	}
	if FullKey("ab", "c") == FullKey("a", "bc") {
		t.Error("ambiguous field boundaries")
	}
}

// One request per lease: the client no longer asks for the engine first.
func TestLeaseIsOneRequest(t *testing.T) {
	f := newFake()
	cl, _, _ := daemon(t, f, nil)
	var paths []string
	var mu sync.Mutex
	base := cl.hc.Transport
	cl.hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		return base.RoundTrip(r)
	})
	var out, errw strings.Builder
	o := leaseOpts(cl, "goose up", &out, &errw)
	if err := RunLease(context.Background(), o); err != nil { // builds: lease + finish
		t.Fatal(err)
	}
	mu.Lock()
	paths = nil
	mu.Unlock()
	out.Reset()
	if err := RunLease(context.Background(), o); err != nil { // a hit
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "POST /v1/lease" {
		t.Fatalf("a lease made these requests: %v", paths)
	}
	// SILO_DB_KEY is the full key's first 12 (what names the database), not the client's
	if !strings.Contains(out.String(), "export SILO_DB_KEY=") {
		t.Fatalf("no SILO_DB_KEY: %s", out.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSparesOfTwoTemplatesStayWithinMaxLeases(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.NoSpare = false; s.MaxLeases = 3 })
	other := Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "other"})
	mustBuild(t, m, leaseReq("a")) // 1 lease; spare for A: 2 in all
	m.WaitIdle()
	mustBuild(t, m, LeaseRequest{Key: other, Project: "o", Holder: "job-o"}) // 2 leases + A's spare = 3: no room for B's
	m.WaitIdle()
	total := len(spareNames(f))
	for n := range f.names() {
		if strings.HasPrefix(n, prefixLease) {
			total++
		}
	}
	if total > 3 {
		t.Fatalf("leases and spares together are %d, max_leases is 3", total)
	}
}

// heldRename takes the manager's lock when a spare is renamed and gives it back 100 ms later, so the lease cannot
// give its names back in between. early is set when the background work starts without waiting for that.
type heldRename struct {
	*fakeEngine
	m     *Manager
	early atomic.Bool
}

func (e *heldRename) Rename(ctx context.Context, from, to, comment string) error {
	err := e.fakeEngine.Rename(ctx, from, to, comment)
	e.m.mu.Lock()
	time.AfterFunc(100*time.Millisecond, e.m.mu.Unlock)
	return err
}

func (e *heldRename) SetComment(ctx context.Context, name, comment string) error {
	if e.m.mu.TryLock() {
		e.m.mu.Unlock()
	} else {
		e.early.Store(true)
	}
	return e.fakeEngine.SetComment(ctx, name, comment)
}

// The refill counts reserved names as databases still being made. A lease must give its own back first, or the
// spare it has just renamed is counted once more and, near max_leases, none is made in its place.
func TestLeaseGivesItsNamesBackBeforeTheRefillStarts(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, withSpares)
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	e := &heldRename{fakeEngine: f, m: m}
	m.Eng = e
	if res, err := m.Lease(ctx, leaseReq("b")); err != nil || !res.Spare {
		t.Fatalf("want the spare: %+v %v", res, err)
	}
	m.WaitIdle()
	if e.early.Load() {
		t.Fatal("the refill started while the lease still held its names")
	}
}

func leaseNames(f *fakeEngine) []string {
	var out []string
	for n := range f.names() {
		if strings.HasPrefix(n, prefixLease) {
			out = append(out, n)
		}
	}
	return out
}

func defaultSpares(s *Settings) { s.NoSpare = false } // Spares is not set

func TestTwoLeasesAtOnceBothTakeASpareAndBothAreMadeAgain(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, defaultSpares)
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if got := spareNames(f); len(got) != 2 {
		t.Fatalf("two spares by default, got %v", got)
	}
	for round := range 2 {
		f.copyDelay = 200 * time.Millisecond // a copy cannot pass for a rename
		copies, renames := f.nCopies(), f.nRenames()
		var got [2]LeaseResult
		var errs [2]error
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got[i], errs[i] = m.Lease(context.Background(), leaseReq(string(rune('b'+i))))
			}()
		}
		close(start)
		wg.Wait()
		for i, r := range got {
			if errs[i] != nil || !r.Spare || len(r.Leases) != 1 || r.CopyMS >= 200 {
				t.Fatalf("round %d: lease %d must be a spare: %+v %v", round, i, r, errs[i])
			}
		}
		if got[0].Leases[0].DB == got[1].Leases[0].DB || f.nRenames()-renames != 2 {
			t.Fatalf("round %d: %v %v, %d renames", round, got[0].Leases, got[1].Leases, f.nRenames()-renames)
		}
		m.WaitIdle()
		if s := spareNames(f); len(s) != 2 || f.nCopies()-copies != 2 {
			t.Fatalf("round %d: both spares are made again, and no more: %v, %d copies", round, s, f.nCopies()-copies)
		}
		f.copyDelay = 0
	}
}

func TestSparesSetting(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*Settings)
		want int
	}{
		{"unset", defaultSpares, 2}, {"0", nSpares(0), 0}, {"1", nSpares(1), 1}, {"5", nSpares(5), 5},
		{"NoSpare wins", func(s *Settings) { nSpares(5)(s); s.NoSpare = true }, 0},
	} {
		f, c := newFake(), newClock()
		m := newMgr(f, c, tc.set)
		mustBuild(t, m, leaseReq("a"))
		m.WaitIdle()
		for range 3 { // asking again makes no more
			m.refill(context.Background(), testKey, "p")
		}
		got := spareNames(f)
		for i := range tc.want {
			if !f.names()[SpareName(testKey, i)] {
				t.Errorf("%s: no %s", tc.name, SpareName(testKey, i))
			}
		}
		if len(got) != tc.want {
			t.Errorf("%s: %d spares, want %d: %v", tc.name, len(got), tc.want, got)
		}
	}
}

func TestPerPackageLeaseTakesEveryReadySpare(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nSpares(2))
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	copies := f.nCopies()
	req := leaseReq("b")
	req.N = 3
	res, err := m.Lease(context.Background(), req)
	if err != nil || !res.Spare || len(res.Leases) != 3 || f.nRenames() != 2 {
		t.Fatalf("%+v %v, %d renames", res, err, f.nRenames())
	}
	m.WaitIdle()
	if n := f.nCopies() - copies; n != 3 || len(spareNames(f)) != 2 || len(leaseNames(f)) != 4 { // the third lease, and two spares
		t.Fatalf("%d copies, spares %v, leases %v", n, spareNames(f), leaseNames(f))
	}
}

func TestManySparesStayWithinMaxLeasesAndGiveWay(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { nSpares(8)(s); s.MaxLeases = 4 })
	other := Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "other"})
	mustBuild(t, m, LeaseRequest{Key: other, Project: "o", Holder: "job-o"})
	m.WaitIdle()
	if n := len(spareNames(f)); n != 3 {
		t.Fatalf("1 lease and 3 spares fill max_leases: %v", spareNames(f))
	}
	for i := range 3 { // every place the spares hold is a lease's when a job asks
		req := leaseReq(string(rune('a' + i)))
		if i == 0 {
			mustBuild(t, m, req)
		} else if _, err := m.Lease(context.Background(), req); err != nil {
			t.Fatalf("a spare must never make a real lease fail: %v", err)
		}
		m.WaitIdle()
		if n := len(spareNames(f)) + len(leaseNames(f)); n != 4 {
			t.Fatalf("lease %d: leases %v and spares %v, max_leases is 4", i, leaseNames(f), spareNames(f))
		}
	}
	if len(leaseNames(f)) != 4 {
		t.Fatalf("%v", leaseNames(f))
	}
	if _, err := m.Lease(context.Background(), leaseReq("z")); !errors.Is(err, ErrLeaseLimit) {
		t.Fatalf("want the lease limit, got %v", err)
	}
}

func TestManySparesStopAtTheRAMMark(t *testing.T) {
	f, c := newFake(), newClock()
	// 10 MiB per database: template + lease + 2 spares = 40 MiB; a third would make 50, above 90% of 50 MiB
	m := newMgr(f, c, func(s *Settings) { nSpares(8)(s); s.TmpfsBytes = 50 << 20 })
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	if got := spareNames(f); len(got) != 2 {
		t.Fatalf("want the 2 that fit under the high-water mark, got %v", got)
	}
}

// Refills of several templates at once look at the same free places and the same free RAM.
func TestRefillsAtOnceDoNotOverfillTheHost(t *testing.T) {
	for name, limit := range map[string]func(*Settings){
		"max_leases": func(s *Settings) { s.MaxLeases = 10 },
		"RAM":        func(s *Settings) { s.TmpfsBytes = 160 << 20 }, // 144 MiB is the mark: 14 databases of 10 MiB
	} {
		f, c := newFake(), newClock()
		m := newMgr(f, c, func(s *Settings) { limit(s) })
		var keys []string
		for i := range 6 {
			keys = append(keys, Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: string(rune('a' + i))}))
			mustBuild(t, m, LeaseRequest{Key: keys[i], Project: "p", Holder: "h"})
		}
		m.WaitIdle()
		nSpares(4)(&m.Set)
		f.copyDelay = 5 * time.Millisecond
		var wg sync.WaitGroup
		for _, k := range keys {
			wg.Add(1)
			go func() { defer wg.Done(); m.refill(context.Background(), k, "p") }()
		}
		wg.Wait()
		dbs, spares := len(f.names()), len(spareNames(f))
		if want := map[string]int{"max_leases": 4, "RAM": 2}[name]; spares != want {
			t.Errorf("%s: %d spares of %d databases, want %d", name, spares, dbs, want)
		}
	}
}

func TestSweepDropsSparesBeyondTheSetting(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nSpares(4))
	mustBuild(t, m, leaseReq("a"))
	m.WaitIdle()
	for _, want := range []int{4, 1, 0} { // the daemon starts again with fewer
		m2 := newMgr(f, c, nSpares(want))
		if _, err := m2.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := spareNames(f); len(got) != want {
			t.Errorf("spares: %d leaves %v", want, got)
		}
	}
}

// slowRows runs between once, after the first measuring of the databases and before its caller gets the answer.
type slowRows struct {
	*fakeEngine
	once    sync.Once
	between func()
}

func (e *slowRows) Rows(ctx context.Context) ([]Row, error) {
	rows, err := e.fakeEngine.Rows(ctx)
	e.once.Do(e.between)
	return rows, err
}

// Measuring takes a while. A place that another template's refill took meanwhile is not free any more.
func TestRefillCountsWhatWasMadeWhileItMeasured(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.MaxLeases = 3 })
	other := Key(KeyInputs{Engine: "postgres", ImageID: "sha256:fake", Migrate: "other"})
	mustBuild(t, m, leaseReq("a"))
	mustBuild(t, m, LeaseRequest{Key: other, Project: "o", Holder: "job-o"}) // 2 leases: room for one spare
	m.WaitIdle()
	nSpares(1)(&m.Set)
	e := &slowRows{fakeEngine: f}
	e.between = func() {
		f.CreateFromTemplate(context.Background(), SpareName(other, 0), TemplateName(other), Meta{Kind: "spare", Key: other}.comment())
	}
	m.Eng = e
	m.refill(context.Background(), testKey, "p")
	if got := spareNames(f); len(got) != 1 || got[0] != SpareName(other, 0) {
		t.Fatalf("2 leases and %v, max_leases is 3", got)
	}
}
