package scan

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

var idleNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return idleNow.Add(-d) }

// allocated is the bytes the filesystem allocated for path and everything below it (st_blocks * 512).
func allocated(t *testing.T, path string) int64 {
	t.Helper()
	var n int64
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(p, &st); err != nil {
			return err
		}
		n += int64(st.Blocks) * 512
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBucketsCutoffsAreInclusiveAndCumulative(t *testing.T) {
	h := time.Hour
	units := []Unit{
		{100, ago(1 * h)},      // under every cutoff
		{200, ago(2 * h)},      // exactly 2h
		{400, ago(6 * 24 * h)}, // 6d: counts for 2h,1d,3d but not 7d
		{800, ago(7 * 24 * h)}, // exactly 7d
		{1600, ago(40 * 24 * h)},
		{3200, time.Time{}}, // no mtime: idle for all
	}
	b := Buckets(units, idleNow)
	want := map[int]int64{2: 200 + 400 + 800 + 1600 + 3200, 24: 400 + 800 + 1600 + 3200, 72: 400 + 800 + 1600 + 3200,
		168: 800 + 1600 + 3200, 336: 1600 + 3200, 720: 1600 + 3200}
	for _, x := range b {
		if x.Bytes != want[x.Hours] {
			t.Errorf("bucket %dh = %d, want %d", x.Hours, x.Bytes, want[x.Hours])
		}
	}
	if len(b) != 6 {
		t.Fatalf("buckets %v", b)
	}
}

func writeAged(t *testing.T, path string, n int, age time.Duration) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, ago(age), ago(age))
}

func TestWalkChildrenUsesNewestInside(t *testing.T) {
	h := time.Hour
	root := t.TempDir()
	writeAged(t, filepath.Join(root, "old/a"), 50000, 40*24*h)
	writeAged(t, filepath.Join(root, "mixed/a"), 50000, 40*24*h)
	writeAged(t, filepath.Join(root, "mixed/deep/b"), 50000, 1*h) // one live file keeps the whole child
	writeAged(t, filepath.Join(root, "idle8d"), 50000, 8*24*h)
	for _, d := range []string{"old", "mixed", "mixed/deep"} {
		os.Chtimes(filepath.Join(root, d), ago(40*24*h), ago(40*24*h))
	}
	st, err := walkDir(context.Background(), root, 2, "children", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	if got := BytesIdle(st.Idle, 720); got < 50000 || got >= 100000 {
		t.Errorf("30d idle = %d: want only the old child (about 50k)", got)
	}
	if got := BytesIdle(st.Idle, 168); got < 100000 || got >= 150000 {
		t.Errorf("7d idle = %d: want old + idle8d, not mixed", got)
	}
	if BytesIdle(st.Idle, 2) != BytesIdle(st.Idle, 168) {
		t.Errorf("2h bucket %d must equal the 7d bucket %d here: mixed has a 1h-old file", BytesIdle(st.Idle, 2), BytesIdle(st.Idle, 168))
	}
}

func TestWalkFilesBucketsEachFileByOwnMtime(t *testing.T) {
	h := time.Hour
	root := t.TempDir()
	writeAged(t, filepath.Join(root, "x/old"), 50000, 20*24*h)
	writeAged(t, filepath.Join(root, "x/new"), 50000, 1*h)
	writeAged(t, filepath.Join(root, "y/mid"), 50000, 2*24*h)
	st, err := walkDir(context.Background(), root, 2, "files", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	if o, m, n := BytesIdle(st.Idle, 336), BytesIdle(st.Idle, 24), BytesIdle(st.Idle, 2); !(o >= 50000 && o < 100000 && m >= 100000 && m < 150000 && n == m) {
		t.Errorf("14d %d, 1d %d, 2h %d", o, m, n)
	}
}

func TestWalkWholeRecordsNoBuckets(t *testing.T) {
	root := t.TempDir()
	writeAged(t, filepath.Join(root, "a"), 10, 30*24*time.Hour)
	st, _ := walkDir(context.Background(), root, 2, "", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if st.Idle != nil {
		t.Errorf("whole mode recorded buckets: %v", st.Idle)
	}
}

func TestDiskBurstFromHistoryAndThisScan(t *testing.T) {
	d := Disk{Mount: "/", Used: 70 << 30}
	prev := &Snapshot{Time: idleNow.Add(-20 * time.Minute), Disks: []Disk{{Mount: "/", Used: 55 << 30}}}
	old := &Snapshot{Time: idleNow.Add(-9 * 24 * time.Hour), Disks: []Disk{{Mount: "/", Used: 1 << 30}}}
	if got := diskBurst(d, []*Snapshot{old, prev}, idleNow); got != 15<<30 {
		t.Errorf("burst %d", got)
	}
	if got := diskBurst(d, nil, idleNow); got != 0 {
		t.Errorf("no history: %d", got)
	}
}

func TestEvictionsFileKeepsSevenDaysAndSums(t *testing.T) {
	dir := t.TempDir()
	old := idleNow.Add(-8 * 24 * time.Hour)
	if err := AppendEvictions(dir, old, []Eviction{{Time: old, Mount: "/", Hours: 168, Bytes: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := AppendEvictions(dir, idleNow, []Eviction{{Time: idleNow, Mount: "/", Hours: 168, Bytes: 5}, {Time: idleNow, Mount: "/", Hours: 720, Bytes: 7}, {Time: idleNow, Mount: "/data", Hours: 0, Bytes: 9}}); err != nil {
		t.Fatal(err)
	}
	ev := ReadEvictions(dir, idleNow)
	total, by := EvictedByMount(ev, "/")
	if len(ev) != 3 || total != 12 || by[168] != 5 || by[720] != 7 {
		t.Fatalf("%+v total %d %v: the 8-day-old entry must be gone", ev, total, by)
	}
}

// A read-mostly cache file (cargo .crate, npm tarball) is written once and then only read:
// a recent atime is use, so it must not land in an old idle bucket.
func TestWalkFilesCountsARecentReadAsUse(t *testing.T) {
	h := time.Hour
	root := t.TempDir()
	writeAged(t, filepath.Join(root, "read-yesterday"), 50000, 20*24*h)
	p := filepath.Join(root, "read-yesterday")
	if err := os.Chtimes(p, ago(20*h), ago(20*24*h)); err != nil { // atime 20h ago, mtime 20d ago
		t.Fatal(err)
	}
	writeAged(t, filepath.Join(root, "untouched"), 50000, 20*24*h)
	st, err := walkDir(context.Background(), root, 2, "files", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	if o, d := BytesIdle(st.Idle, 336), BytesIdle(st.Idle, 24); !(o >= 50000 && o < 100000 && d == o) {
		t.Errorf("idle >=14d %d, >=1d %d: only the untouched file is idle", o, d)
	}
}

// A unit of evict checkouts is a directory holding .git at any depth; a .git inside one does not start another,
// and files outside every checkout are measured but belong to no unit.
func TestWalkCheckoutsBucketsByCheckoutNotByChild(t *testing.T) {
	h := time.Hour
	root := t.TempDir()
	co := func(dir string, d time.Duration) {
		writeAged(t, filepath.Join(root, dir, ".git/HEAD"), 40000, d)
		writeAged(t, filepath.Join(root, dir, "src/a.go"), 40000, d)
		for _, p := range []string{".git", "src", "."} {
			os.Chtimes(filepath.Join(root, dir, p), ago(d), ago(d))
		}
	}
	co("0/acme/api", 20*24*h)
	co("0/acme/web", 1*h)
	co("1/a/b/c/project", 10*24*h)
	// a submodule inside the stale checkout: part of it, no second unit
	sub := filepath.Join(root, "0/acme/api/vendor/sub")
	writeAged(t, filepath.Join(sub, ".git"), 40000, 20*24*h)
	for _, d := range []string{sub, filepath.Dir(sub)} {
		os.Chtimes(d, ago(20*24*h), ago(20*24*h))
	}
	os.Chtimes(filepath.Join(root, "0/acme/api"), ago(20*24*h), ago(20*24*h))
	writeAged(t, filepath.Join(root, "0/stray.txt"), 400000, 90*24*h) // outside every checkout
	size := func(dir string) int64 {
		st, err := WalkDir(filepath.Join(root, dir), 1)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size
	}
	old20, fresh, old10 := size("0/acme/api"), size("0/acme/web"), size("1/a/b/c/project")
	st, err := walkDir(context.Background(), root, 2, "checkouts", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	for hours, want := range map[int]int64{2: old20 + old10, 24: old20 + old10, 168: old20 + old10, 336: old20, 720: 0} {
		if got := BytesIdle(st.Idle, hours); got != want {
			t.Errorf("idle %dh = %d, want %d (fresh checkout %d stays out)", hours, got, want, fresh)
		}
	}
	if st.Size <= old20+old10+fresh { // the stray file and the directories between checkouts are in the size only
		t.Errorf("size %d must exceed the three checkouts %d", st.Size, old20+old10+fresh)
	}
}

// evict: gradle buckets a Gradle home by unit, with each class's idle time over its refill cost: a build cache
// entry idle 10 d counts for the 7 d bucket, the same age in modules-2 (x8) does not, and the newest version
// cache and wrapper dist are in no bucket at all.
func TestWalkGradleBucketsByUnitAndClass(t *testing.T) {
	h := time.Hour
	root := t.TempDir()
	writeAged(t, filepath.Join(root, "caches/build-cache-1/e1"), 4096*10, 10*24*h)
	writeAged(t, filepath.Join(root, "caches/modules-2/files-2.1/a.jar"), 4096*25, 10*24*h)
	writeAged(t, filepath.Join(root, "caches/8.10.2/a"), 4096*5, 10*24*h) // the newest version: protected
	writeAged(t, filepath.Join(root, "caches/8.9/a"), 4096*8, 20*24*h)
	writeAged(t, filepath.Join(root, "wrapper/dists/gradle-8.10.2-bin/h/z"), 4096*10, 10*24*h) // protected
	writeAged(t, filepath.Join(root, "native/x"), 4096*15, 90*24*h)                            // no unit
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {                    // a home's directories carry their newest file's age
		if err == nil && d.IsDir() {
			os.Chtimes(p, ago(90*24*h), ago(90*24*h))
		}
		return nil
	})
	st, err := walkDir(context.Background(), root, 2, "gradle", idleNow, func(s *syscall.Stat_t, _ string) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	// Sizes are allocated bytes, directories included: ext4 gives a directory a block, APFS none, so the
	// expected totals are measured on this filesystem rather than assumed.
	cacheEntry := allocated(t, filepath.Join(root, "caches/build-cache-1/e1"))
	oldVersion := allocated(t, filepath.Join(root, "caches/8.9"))
	modules := allocated(t, filepath.Join(root, "caches/modules-2"))
	// 7 d bucket: build-cache entry (10 d) and caches/8.9 (20 d / 2 = 10 d); modules-2 is 10 d / 8 = 1.25 d
	if got, want := BytesIdle(st.Idle, 168), cacheEntry+oldVersion; got != want {
		t.Errorf("7d idle = %d, want %d: the build cache entry + caches/8.9 only", got, want)
	}
	// 24h bucket adds modules-2 (1.25 d)
	if got, want := BytesIdle(st.Idle, 24), cacheEntry+oldVersion+modules; got != want {
		t.Errorf("1d idle = %d, want %d: modules-2 joins at 1.25 d", got, want)
	}
	if BytesIdle(st.Idle, 720) != 0 {
		t.Errorf("30d idle = %d, want 0: nothing is that stale once the class factor is applied", BytesIdle(st.Idle, 720))
	}
}
