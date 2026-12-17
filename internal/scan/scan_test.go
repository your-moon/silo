package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
)

func nil2() *config.Config { return config.Default() }

func TestWalkDirCountsAllocatedBlocksAndSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "big"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(root, "a", "f1"), make([]byte, 100_000), 0o644)
	os.WriteFile(filepath.Join(root, "a", "b", "f2"), []byte("x"), 0o644)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	newer := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(filepath.Join(root, "a", "f1"), old, old)
	os.Chtimes(filepath.Join(root, "a", "b", "f2"), newer, newer)
	os.Chtimes(filepath.Join(root, "a", "b"), old, old)
	os.Chtimes(filepath.Join(root, "a"), old, old)
	os.Chtimes(filepath.Join(root), old, old)

	st, err := WalkDir(root, 4)
	if err != nil {
		t.Fatal(err)
	}
	if st.Files != 2 {
		t.Errorf("files = %d, want 2 (symlink target must not be followed)", st.Files)
	}
	if st.Size < 100_000 || st.Size > 400_000 {
		t.Errorf("size = %d, want about 100 kB of allocated blocks and no 1 MiB from the symlink", st.Size)
	}
	if !st.Newest.Equal(newer) {
		t.Errorf("newest = %v, want %v", st.Newest, newer)
	}
}

func TestWalkDirHardLinkCountedOnce(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "one"), make([]byte, 200_000), 0o644)
	if err := os.Link(filepath.Join(root, "one"), filepath.Join(root, "two")); err != nil {
		t.Skip("no hard links here")
	}
	st, _ := WalkDir(root, 2)
	if st.Size > 300_000 {
		t.Errorf("size = %d, hard link counted twice", st.Size)
	}
}

func TestMountForLongestPrefix(t *testing.T) {
	disks := []Disk{{Mount: "/"}, {Mount: "/srv/ci/data"}, {Mount: "/srv/ci/datax"}}
	for p, want := range map[string]string{
		"/srv/ci/data/ci-cache/athens": "/srv/ci/data", "/srv/ci/data": "/srv/ci/data", "/var/lib/docker": "/",
		"/srv/ci/datax/a": "/srv/ci/datax", "/srv/ci/data2/a": "/", "": "",
	} {
		if got := MountFor(disks, p); got != want {
			t.Errorf("MountFor(%q) = %q, want %q", p, got, want)
		}
	}
}

func TestOwnerRules(t *testing.T) {
	c := config.Default()
	it := Item{Kind: KindVolume, Name: "runner-abc-project-101-concurrent-0-cache-ff"}
	assignOwner(c, &it)
	if it.Owner != "project-101" {
		t.Errorf("owner = %q", it.Owner)
	}
	it = Item{Kind: KindDir, Name: "x", Path: "/srv/mystery"}
	assignOwner(c, &it)
	if it.Owner != OwnerUnknown {
		t.Errorf("owner = %q, want unknown", it.Owner)
	}
}

func TestMountinfoFixtureDedupesAndExcludes(t *testing.T) {
	f, err := os.Open("../../testdata/mountinfo.ci-1.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	all, err := parseMountinfo(f)
	if err != nil || len(all) < 20 {
		t.Fatalf("len=%d err=%v", len(all), err)
	}
	got := map[string]string{}
	for _, m := range selectMounts(all, nil) {
		got[m.Mount] = m.FS
	}
	for _, want := range []string{"/", "/srv/ci/data", "/boot"} {
		if got[want] == "" {
			t.Errorf("%s missing from %v", want, got)
		}
	}
	for m, fs := range got {
		if fs == "overlay" || fs == "proc" || fs == "tmpfs" || strings.HasPrefix(m, "/var/lib/docker/") || strings.HasPrefix(m, "/sys") {
			t.Errorf("pseudo mount kept: %s %s", m, fs)
		}
		if strings.HasPrefix(m, "/srv/ci/data/") || strings.HasPrefix(m, "/tmp/") {
			t.Errorf("bind mount of an already listed device kept: %s", m)
		}
	}
	withTmp := selectMounts(all, []string{"/run"})
	found := false
	for _, m := range withTmp {
		found = found || m.Mount == "/run"
	}
	if !found {
		t.Error("tmpfs listed in config must be kept")
	}
}

func TestMountinfoEscapedSpaces(t *testing.T) {
	m, _ := parseMountinfo(strings.NewReader("36 35 8:1 / /mnt/my\\040disk rw - ext4 /dev/sda1 rw\n"))
	if len(m) != 1 || m[0].Mount != "/mnt/my disk" || m[0].FS != "ext4" || m[0].Dev != "8:1" {
		t.Errorf("%+v", m)
	}
}

type fakeRunner map[string][]byte

func (f fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if b, ok := f[strings.Join(args, " ")]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}

func TestDockerFallsBackToCLIAndMarksSizesApproximate(t *testing.T) {
	r := fakeRunner{
		"info --format {{.DockerRootDir}}": []byte("/var/lib/docker\n"),
		"system df -v --format json":       read(t, "sysdf.ci-1.json"),
	}
	snap := &Snapshot{}
	items, root, _, warns := collectDocker(context.Background(),
		Options{Config: config.Default(), Runner: r, Socket: "/nonexistent/docker.sock", Now: time.Now()}, snap)
	if root != "/var/lib/docker" || len(items) == 0 {
		t.Fatalf("root=%q items=%d warns=%v", root, len(items), warns)
	}
	for _, it := range items {
		if !it.Approx {
			t.Fatalf("%s: CLI sizes must be marked approximate", it.ID)
		}
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "approximate") {
		t.Errorf("warns = %v", warns)
	}
}

func TestRegistryProject(t *testing.T) {
	hosts := []string{"registry.example.com", "registry.example.com:5050"}
	for ref, want := range map[string]string{
		"registry.example.com/acme/api:prod-1":              "acme/api",
		"registry.example.com/acme/platform/web:latest":     "acme/platform/web",
		"registry.example.com/acme/platform/web@sha256:abc": "acme/platform/web",
		"registry.example.com:5000/acme/web:1":              "",
		"registry.example.com:5050/acme/lint-bot:x":         "acme/lint-bot",
		"node:22":                   "",
		"docker.io/library/node:22": "",
		"registry.example.com/":     "",
	} {
		got, ok := RegistryProject(hosts, ref)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v want %q", ref, got, ok, want)
		}
	}
	if got, ok := RegistryProject(nil, "registry.example.com/acme/api:1"); ok || got != "" {
		t.Errorf("no configured registry host must map nothing, got %q %v", got, ok)
	}
}

func TestStatfsTimeoutKeepsOtherMounts(t *testing.T) {
	stat := func(path string, sf *syscall.Statfs_t) error {
		if path == "/hung" {
			time.Sleep(2 * time.Second)
		}
		if path == "/err" {
			return errors.New("EIO")
		}
		sf.Bsize, sf.Blocks, sf.Bfree, sf.Bavail = 4096, 100, 40, 30
		return nil
	}
	mounts := []mountEntry{{Mount: "/", FS: "ext4"}, {Mount: "/hung", FS: "nfs"}, {Mount: "/err", FS: "ext4"}, {Mount: "/data", FS: "ext4"}}
	start := time.Now()
	disks, warns := disksFromMounts(mounts, stat, 50*time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatalf("a hung mount blocked the scan for %v", time.Since(start))
	}
	if len(disks) != 2 || disks[0].Mount != "/" || disks[1].Mount != "/data" {
		t.Fatalf("disks %+v", disks)
	}
	if disks[0].Used != 60*4096 || disks[0].Free != 30*4096 || disks[0].Size != 100*4096 {
		t.Fatalf("math %+v", disks[0])
	}
	if len(warns) != 2 || !strings.Contains(warns[0], "timed out") || !strings.Contains(warns[1], "EIO") {
		t.Fatalf("warns %v", warns)
	}
}

func TestWalkDoesNotCrossFilesystems(t *testing.T) {
	root := t.TempDir()
	for path, n := range map[string]int{"a/f": 5000, "mnt/big": 100000, "mnt/deep/x": 5000, "b/g": 5000} {
		full := filepath.Join(root, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, make([]byte, n), 0o644)
	}
	same, err := walkDir(context.Background(), root, 2, "", time.Time{}, func(st *syscall.Stat_t, _ string) uint64 { return uint64(st.Dev) })
	if err != nil {
		t.Fatal(err)
	}
	other := func(st *syscall.Stat_t, p string) uint64 {
		if strings.HasSuffix(p, "/mnt") || strings.Contains(p, "/mnt/") {
			return uint64(st.Dev) + 1 // looks like a mounted filesystem
		}
		return uint64(st.Dev)
	}
	cut, err := walkDir(context.Background(), root, 2, "", time.Time{}, other)
	if err != nil {
		t.Fatal(err)
	}
	if same.Files != 4 || cut.Files != 2 {
		t.Fatalf("files same-fs %d, with mnt on another fs %d (want 4 and 2)", same.Files, cut.Files)
	}
	if cut.Size >= same.Size-90000 {
		t.Fatalf("size not reduced: %d vs %d", cut.Size, same.Size)
	}
}

func TestWalkDirOnARegularFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "disk.qcow2")
	os.WriteFile(f, make([]byte, 64<<10), 0o644)
	st, err := WalkDir(f, 2)
	if err != nil || st.Files != 1 || st.Size < 64<<10 || st.Partial {
		t.Fatalf("%+v %v", st, err)
	}
}

// ci-2 mounts ci-1's Go build cache over virtiofs: that is another machine's disk, not a disk here.
func TestSelectMountsSkipsSharedAndRemoteFilesystems(t *testing.T) {
	all := []mountEntry{
		{Dev: "8:1", Mount: "/", FS: "ext4"},
		{Dev: "0:50", Mount: "/tmp/ci-go-cache-1005/build", FS: "virtiofs", Source: "gobuild"},
		{Dev: "0:51", Mount: "/mnt/a", FS: "fuse.sshfs"},
		{Dev: "0:52", Mount: "/mnt/b", FS: "nfs4"},
		{Dev: "0:53", Mount: "/mnt/c", FS: "cifs"},
		{Dev: "0:54", Mount: "/mnt/d", FS: "9p"},
		{Dev: "0:55", Mount: "/mnt/e", FS: "fuse"},
		{Dev: "8:17", Mount: "/data", FS: "xfs"},
	}
	var got []string
	for _, m := range selectMounts(all, nil) {
		got = append(got, m.Mount)
	}
	if strings.Join(got, " ") != "/ /data" {
		t.Fatalf("disks %v, want only the local block filesystems", got)
	}
}

func TestMountMissingInThisNamespaceIsSkippedSilently(t *testing.T) {
	stat := func(path string, sf *syscall.Statfs_t) error {
		if path == "/tmp/ci-go-cache-1005/build" {
			return &os.PathError{Op: "statfs", Path: path, Err: syscall.ENOENT}
		}
		sf.Bsize, sf.Blocks, sf.Bfree, sf.Bavail = 4096, 100, 40, 30
		return nil
	}
	mounts := []mountEntry{{Mount: "/", FS: "ext4"}, {Mount: "/tmp/ci-go-cache-1005/build", FS: "ext4"}}
	disks, warns := disksFromMounts(mounts, stat, time.Second)
	if len(disks) != 1 || len(warns) != 0 {
		t.Fatalf("disks %+v warns %v: a mount missing here must not warn (a warning makes the snapshot partial)", disks, warns)
	}
}

func TestRemoteFSFlagsADirectoryOnASharedMount(t *testing.T) {
	all := []mountEntry{
		{Mount: "/", FS: "ext4"},
		{Mount: "/var/lib/ci-cache/ci-go-cache-1005/build", FS: "virtiofs"},
		{Mount: "/home", FS: "ext4"},
		{Mount: "/mnt/overlaid", FS: "nfs4"},
		{Mount: "/mnt/overlaid/local", FS: "ext4"}, // a local bind laid over the remote one
	}
	for path, want := range map[string]string{
		"/var/lib/ci-cache/ci-go-cache-1005/build":       "virtiofs",
		"/var/lib/ci-cache/ci-go-cache-1005/build/ab/cd": "virtiofs",
		"/var/lib/ci-cache/ci-go-cache-1005/mod":         "",
		"/var/lib/ci-cache/ci-go-cache-1005/buildx":      "",
		"/home/gitlab-runner/builds":                     "",
		"/mnt/overlaid/x":                                "nfs4",
		"/mnt/overlaid/local/x":                          "",
	} {
		if got := remoteFS(all, path); got != want {
			t.Errorf("%s: %q want %q", path, got, want)
		}
	}
	items := []Item{{Kind: KindDir, Path: "/var/lib/ci-cache/ci-go-cache-1005/build"}, {Kind: KindDir, Path: "/var/lib/ci-cache/ci-go-cache-1005/mod"}, {Kind: KindImage, Path: "/var/lib/ci-cache/ci-go-cache-1005/build"}}
	markRemote(items, all)
	if items[0].Remote != "virtiofs" || items[1].Remote != "" || items[2].Remote != "" {
		t.Fatalf("%+v", items)
	}
}

func TestWalkCheckoutsListsEachCheckoutRelativeToTheDirectory(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"0/acme/lint-bot/.git/HEAD", "0/acme/lint-bot/src/a.go", "1/acme/api/.git/HEAD", "1/acme/api/main.go", "1/plain/dir/file"} {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, make([]byte, 8192), 0o644)
	}
	st, err := WalkDirCtx(context.Background(), root, 2, "checkouts", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, c := range st.Checkouts {
		got[c.Path] = c.Size
		if c.LastUsed.IsZero() {
			t.Errorf("%s: no last use", c.Path)
		}
	}
	if len(got) != 2 || got["0/acme/lint-bot"] == 0 || got["1/acme/api"] == 0 {
		t.Fatalf("checkouts %v: want the two git checkouts, not the plain directory", got)
	}
	if plain, _ := WalkDirCtx(context.Background(), root, 2, "", time.Now()); len(plain.Checkouts) != 0 {
		t.Error("only evict checkouts lists checkouts")
	}
}

func TestCollectDirsSetsTheFleetIdentity(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"ci-go-cache-996/build", "ci-npm-cache"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
		os.WriteFile(filepath.Join(root, d, "f"), []byte("x"), 0o644)
	}
	cfg := &config.Config{Caches: []config.Cache{
		{Name: "go-build", Identity: "go-build", Path: root + "/ci-go-cache-*/build", Kind: "job-cache"},
		{Name: "host-tmp", Identity: "job-cache", Path: root + "/ci-npm-*", Kind: "job-cache"},
		{Name: "plain", Path: root + "/ci-go-cache-996", Kind: "job-cache"},
	}}
	snap := runDirs(t, cfg, nil, t0, 0)
	ids := map[string]string{}
	for _, it := range snap.Items {
		ids[it.Name] = it.Identity
	}
	if ids["go-build/build"] != "go-build/build" || ids["host-tmp/ci-npm-cache"] != "job-cache/ci-npm-cache" || ids["plain"] != "plain" {
		t.Fatalf("%v", ids)
	}
}

// A glob entry names cache directories. A plain file or a symlink next to them (cargo's .crates.toml beside
// registry/) is not one: apply can only empty a plain directory, so such a match made every run fail.
func TestCollectDirsSkipsGlobMatchesThatAreNotDirectories(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "registry"), 0o755)
	os.WriteFile(filepath.Join(root, "registry", "f"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, ".crates.toml"), []byte("x"), 0o644)
	os.Symlink(filepath.Join(root, "registry"), filepath.Join(root, "link"))
	cfg := &config.Config{Caches: []config.Cache{{Name: "cargo-home", Path: root + "/*", Kind: "job-cache", Clean: true}}}
	snap := runDirs(t, cfg, nil, t0, 0)
	var names []string
	for _, it := range snap.Items {
		names = append(names, it.Name)
	}
	if len(names) != 1 || names[0] != "cargo-home/registry" {
		t.Fatalf("items %v, want only cargo-home/registry", names)
	}
}
