package db

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/memo"
)

func TestKeyDependsOnEveryInput(t *testing.T) {
	base := KeyInputs{Engine: "postgres", ImageID: "sha256:a", Migrate: "goose up", Files: []memo.FileID{{Path: "m/1.sql", ID: "g:1"}, {Path: "m/2.sql", ID: "g:2"}}}
	k := Key(base)
	for name, mut := range map[string]func(*KeyInputs){
		"image":   func(i *KeyInputs) { i.ImageID = "sha256:b" },
		"migrate": func(i *KeyInputs) { i.Migrate = "goose up -v" },
		"file id": func(i *KeyInputs) {
			i.Files = []memo.FileID{{Path: "m/1.sql", ID: "g:1"}, {Path: "m/2.sql", ID: "c:edited"}}
		},
		"file path": func(i *KeyInputs) {
			i.Files = []memo.FileID{{Path: "m/1.sql", ID: "g:1"}, {Path: "m/3.sql", ID: "g:2"}}
		},
		"file gone": func(i *KeyInputs) { i.Files = i.Files[:1] },
		"engine":    func(i *KeyInputs) { i.Engine = "mysql" },
	} {
		in := base
		in.Files = append([]memo.FileID(nil), base.Files...)
		mut(&in)
		if Key(in) == k {
			t.Errorf("changing %s did not change the key", name)
		}
	}
	in := base
	in.Files = []memo.FileID{base.Files[1], base.Files[0]}
	if Key(in) != k {
		t.Error("the order of files changed the key")
	}
	// length prefixes: moving a character between a file's path and its id must not collide
	a := Key(KeyInputs{Files: []memo.FileID{{Path: "a", ID: "bc"}}})
	b := Key(KeyInputs{Files: []memo.FileID{{Path: "ab", ID: "c"}}})
	if a == b {
		t.Error("field boundaries are ambiguous")
	}
}

func TestNames(t *testing.T) {
	if got := TemplateName(testKey); got != "tpl_"+testKey[:12] {
		t.Fatal(got)
	}
	if LeaseName(testKey, 0) != LeaseName(testKey, 0) || LeaseName(testKey, 0) == LeaseName(testKey, 1) {
		t.Fatal("lease names are not stable per slot")
	}
	for _, n := range []string{TemplateName(testKey), LeaseName(testKey, 3), BuildName(testKey, "0a1b2c")} {
		if !Ours(n) || KeyOf(n) != testKey[:12] {
			t.Errorf("%s: ours=%v key=%q", n, Ours(n), KeyOf(n))
		}
	}
	for _, n := range []string{"postgres", "template1", "tpl_zzzz", "tpl_" + testKey[:12] + "x", "lease_" + testKey[:12], "app"} {
		if Ours(n) {
			t.Errorf("%q must not be ours: silo db would drop a database it did not make", n)
		}
	}
}

func leaseReq(project string) LeaseRequest {
	return LeaseRequest{Key: testKey, Project: project, Holder: "job-" + project}
}

func mustBuild(t *testing.T, m *Manager, req LeaseRequest) LeaseResult {
	t.Helper()
	res, err := m.Lease(context.Background(), req)
	if err != nil || res.Ticket == nil {
		t.Fatalf("want a build ticket, got %+v, %v", res, err)
	}
	out, err := m.FinishBuild(context.Background(), res.Ticket.ID, true, 41000)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMissBuildsOnceThenHits(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	first := mustBuild(t, m, leaseReq("a"))
	if first.Hit || len(first.Leases) != 1 || first.Leases[0].DB != LeaseName(testKey, 0) || first.BuildMS != 41000 {
		t.Fatalf("first: %+v", first)
	}
	second, err := m.Lease(context.Background(), leaseReq("b"))
	if err != nil || !second.Hit || second.Ticket != nil || second.Leases[0].DB != LeaseName(testKey, 1) {
		t.Fatalf("second must copy the template into slot 1: %+v %v", second, err)
	}
	if f.creates != 1 {
		t.Fatalf("migrations ran %d times, want once", f.creates)
	}
	// slot 0 is released, the next job takes it again: same name, so the same DSN
	if n, err := m.Release(context.Background(), nil, "job-a"); err != nil || n != 1 {
		t.Fatalf("release: %d %v", n, err)
	}
	third, _ := m.Lease(context.Background(), leaseReq("c"))
	if third.Leases[0].DB != LeaseName(testKey, 0) {
		t.Fatalf("slot 0 not reused: %+v", third)
	}
	// release is idempotent
	if n, err := m.Release(context.Background(), []string{LeaseName(testKey, 0)}, "job-c"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := m.Release(context.Background(), []string{LeaseName(testKey, 0)}, "job-c"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestPerPackageLeasesDistinctDatabases(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	req := leaseReq("a")
	req.N = 4
	res := mustBuild(t, m, req)
	seen := map[string]bool{}
	for _, l := range res.Leases {
		seen[l.DB] = true
	}
	if len(res.Leases) != 4 || len(seen) != 4 {
		t.Fatalf("%+v", res.Leases)
	}
}

func TestConcurrentSameKeyBuildsOnce(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	const n = 12
	var wg sync.WaitGroup
	tickets := make(chan LeaseResult, n)
	results := make(chan LeaseResult, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := leaseReq("p")
			req.Holder = "job-" + string(rune('a'+i))
			res, err := m.Lease(context.Background(), req)
			if err != nil {
				t.Error(err)
				return
			}
			if res.Ticket != nil {
				tickets <- res
				time.Sleep(50 * time.Millisecond) // the migrations run
				res, err = m.FinishBuild(context.Background(), res.Ticket.ID, true, 50)
				if err != nil {
					t.Error(err)
					return
				}
			}
			results <- res
		}(i)
	}
	wg.Wait()
	close(tickets)
	close(results)
	if len(tickets) != 1 {
		t.Fatalf("%d callers were told to build, want exactly 1", len(tickets))
	}
	if f.creates != 1 {
		t.Fatalf("%d scratch databases created, want 1", f.creates)
	}
	names := map[string]bool{}
	for r := range results {
		if len(r.Leases) != 1 {
			t.Fatalf("%+v", r)
		}
		if names[r.Leases[0].DB] {
			t.Fatalf("lease %s handed out twice", r.Leases[0].DB)
		}
		names[r.Leases[0].DB] = true
	}
	if len(names) != n {
		t.Fatalf("%d leases, want %d", len(names), n)
	}
}

func TestFailedMigrateLeavesNoTemplateAndNextCallerBuilds(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	ctx := context.Background()
	first, err := m.Lease(ctx, leaseReq("a"))
	if err != nil || first.Ticket == nil {
		t.Fatal(first, err)
	}
	waiter := make(chan LeaseResult, 1)
	go func() {
		r, _ := m.Lease(ctx, leaseReq("b"))
		waiter <- r
	}()
	time.Sleep(30 * time.Millisecond)
	if _, err := m.FinishBuild(ctx, first.Ticket.ID, false, 0); err != nil {
		t.Fatal(err)
	}
	r := <-waiter
	if r.Ticket == nil {
		t.Fatalf("the waiter must become the builder after a failed build: %+v", r)
	}
	for n := range f.names() {
		if n == TemplateName(testKey) {
			t.Fatal("a failed migrate left a template")
		}
		if n == first.Ticket.DB {
			t.Fatal("the failed build's database was not dropped")
		}
	}
	if _, err := m.FinishBuild(ctx, first.Ticket.ID, true, 1); !errors.Is(err, ErrUnknownBuild) {
		t.Fatalf("a finished build must not be finishable again: %v", err)
	}
}

func TestTTLSweepDropsExpiredLeasesOnly(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	ctx := context.Background()
	short := leaseReq("a")
	short.TTL = time.Minute
	mustBuild(t, m, short) // slot 0, 1 minute
	long := leaseReq("b")
	long.TTL = time.Hour
	r, _ := m.Lease(ctx, long) // slot 1, 1 hour
	c.Add(2 * time.Minute)
	rep, err := m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ExpiredLeases) != 1 || rep.ExpiredLeases[0] != LeaseName(testKey, 0) {
		t.Fatalf("%+v", rep)
	}
	have := f.names()
	if have[LeaseName(testKey, 0)] || !have[r.Leases[0].DB] || !have[TemplateName(testKey)] {
		t.Fatalf("the sweep dropped the wrong databases: %v", have)
	}
	c.Add(2 * time.Hour)
	rep, _ = m.Sweep(ctx)
	if len(rep.ExpiredLeases) != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestTTLIsCapped(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.MaxTTL = time.Hour })
	req := leaseReq("a")
	req.TTL = 100 * time.Hour
	res := mustBuild(t, m, req)
	if got := res.Leases[0].Expires.Sub(c.Now()); got != time.Hour {
		t.Fatalf("ttl %v, want the cap of 1h", got)
	}
}

func TestLeaseLimit(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.MaxLeases = 2 })
	mustBuild(t, m, leaseReq("a"))
	if _, err := m.Lease(context.Background(), leaseReq("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Lease(context.Background(), leaseReq("c")); !errors.Is(err, ErrLeaseLimit) {
		t.Fatalf("want the lease limit, got %v", err)
	}
}

func TestBuildDeadlineDropsScratchAndFreesWaiters(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, func(s *Settings) { s.BuildTimeout = time.Minute })
	ctx := context.Background()
	first, _ := m.Lease(ctx, leaseReq("a"))
	waiter := make(chan LeaseResult, 1)
	go func() { r, _ := m.Lease(ctx, leaseReq("b")); waiter <- r }()
	time.Sleep(30 * time.Millisecond)
	c.Add(2 * time.Minute) // the builder died
	rep, err := m.Sweep(ctx)
	if err != nil || len(rep.ExpiredBuilds) != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if r := <-waiter; r.Ticket == nil {
		t.Fatalf("the waiter takes over the build: %+v", r)
	}
	if f.names()[first.Ticket.DB] {
		t.Fatal("the dead builder's scratch database is still there")
	}
}

func TestSweepKeepsInFlightBuildAndDropsStrayScratch(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	ctx := context.Background()
	first, _ := m.Lease(ctx, leaseReq("a"))
	stray := BuildName(testKey, "ffffff")
	f.CreateEmpty(ctx, stray, Meta{Kind: "build"}.comment())
	rep, _ := m.Sweep(ctx)
	have := f.names()
	if !have[first.Ticket.DB] {
		t.Fatal("the sweep dropped a build that is in flight")
	}
	if have[stray] || len(rep.Orphans) != 1 {
		t.Fatalf("stray scratch database kept: %v %+v", have, rep)
	}
}

func TestRecoverDropsScratchAndHalfMadeLeasesKeepsTemplates(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	ctx := context.Background()
	mustBuild(t, m, leaseReq("a"))
	f.CreateEmpty(ctx, BuildName(testKey, "aaaaaa"), Meta{Kind: "build"}.comment())
	f.CreateEmpty(ctx, LeaseName(testKey, 7), "") // no comment: the daemon died between create and comment
	gone, err := m.Recover(ctx)
	if err != nil || len(gone) != 2 {
		t.Fatalf("%v %v", gone, err)
	}
	have := f.names()
	if !have[TemplateName(testKey)] || !have[LeaseName(testKey, 0)] {
		t.Fatalf("recover dropped a template or a live lease: %v", have)
	}
}

func TestCopyFailureRollsBackAllLeases(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	mustBuild(t, m, leaseReq("a"))
	f.failCopy = errors.New("disk full")
	req := leaseReq("b")
	req.N = 3
	if _, err := m.Lease(context.Background(), req); err == nil {
		t.Fatal("want the copy error")
	}
	f.failCopy = nil
	next, err := m.Lease(context.Background(), leaseReq("c"))
	if err != nil || next.Leases[0].DB != LeaseName(testKey, 1) {
		t.Fatalf("a failed lease left its slots reserved: %+v %v", next, err)
	}
}

func TestStatusAndSummarize(t *testing.T) {
	f, c := newFake(), newClock()
	m := newMgr(f, c, nil)
	mustBuild(t, m, leaseReq("a"))
	ev := []Event{{Kind: "build", Project: "a", MS: 40000}, {Kind: "hit", Project: "a", MS: 30}, {Kind: "hit", Project: "a", MS: 50}, {Kind: "hit", Project: "b", MS: 10}}
	st := m.Status(context.Background(), ev)
	if len(st.Templates) != 1 || len(st.Leases) != 1 || st.Hits != 3 || st.Builds != 1 || !st.Running {
		t.Fatalf("%+v", st)
	}
	if st.Templates[0].Project != "a" || st.Templates[0].BuildMS != 41000 || st.Leases[0].Holder != "job-a" {
		t.Fatalf("%+v", st)
	}
	if st.Projects[0].Project != "a" || st.Projects[0].HitAvgMS != 40 || st.Projects[0].BuildAvgMS != 40000 {
		t.Fatalf("%+v", st.Projects)
	}
}
