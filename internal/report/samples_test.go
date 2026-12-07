package report

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/ci"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/memo"
	"github.com/your-moon/silo/internal/scan"
)

var updateSamples = flag.Bool("update", false, "rewrite docs/samples/*.html from the synthetic fixtures")

const sampleConfig = `
caches:
  - {name: go-build, path: /var/lib/ci-cache/go-build, owner: ci-shared, kind: job-cache, clean: true, evict: files, identity: go-build/build}
  - {name: runner-builds, path: /home/gitlab-runner/builds/r-ci-1, owner: ci-shared, kind: job-cache, clean: true, evict: checkouts}
  - {name: gradle-home-android, path: /var/lib/ci-cache/gradle-home-android, owner: acme/android-app, kind: job-cache, clean: true, evict: gradle}
budgets:
  - {owner: acme/android-app, max: 20GiB, enforce: true}
  - {owner: '*', max: 15GiB}
keep:
  - {image: 'golang:*'}
`

func hoursAgo(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }

// sampleCI1 is the pool server and runner host of the samples: a 500 GB disk with 20 GB free, below its 25 GB reserve.
func sampleCI1() *scan.Snapshot {
	const gib = int64(1) << 30
	return &scan.Snapshot{
		SchemaVersion: scan.SchemaVersion, Time: now, ReceivedAt: now, Host: "ci-1",
		Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 500e9, Used: 480e9, Free: 20e9, Burst: 8e9}},
		Items: []scan.Item{
			{ID: "dir:/var/lib/ci-cache/go-build", Name: "go-build", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci-shared", Size: 28 * gib, Mount: "/",
				Path: "/var/lib/ci-cache/go-build", LastUsed: hoursAgo(1), LastUsedSrc: "mtime", Evict: "files", Identity: "go-build/build",
				Idle: []scan.IdleBucket{{Hours: 24, Bytes: 12 * gib}, {Hours: 72, Bytes: 7 * gib}, {Hours: 168, Bytes: 3 * gib}}},
			{ID: "dir:/home/gitlab-runner/builds/r-ci-1", Name: "runner-builds/r-ci-1", Kind: scan.KindDir, Sub: "job-cache", Owner: "ci-shared", Size: 9 * gib, Mount: "/",
				Path: "/home/gitlab-runner/builds/r-ci-1", LastUsed: hoursAgo(2), LastUsedSrc: "mtime", Evict: "checkouts",
				Checkouts: []scan.Checkout{
					{Path: "0/acme/android-app", Size: 4 * gib, LastUsed: hoursAgo(2)},
					{Path: "0/acme/api", Size: 3 * gib, LastUsed: hoursAgo(30)},
					{Path: "1/acme/web", Size: 2 * gib, LastUsed: hoursAgo(200)},
				}},
			{ID: "dir:/var/lib/ci-cache/gradle-home-android", Name: "gradle-home-android", Kind: scan.KindDir, Sub: "job-cache", Owner: "acme/android-app", Size: 31 * gib, Mount: "/",
				Path: "/var/lib/ci-cache/gradle-home-android", LastUsed: hoursAgo(10), LastUsedSrc: "mtime", Evict: "gradle"},
			{ID: "image:golang", Name: "golang:1.24", Kind: scan.KindImage, Owner: "ci-shared", Size: 3 * gib, Mount: "/", Ref: "golang:1.24", Tags: []string{"golang:1.24"}, LastUsed: hoursAgo(1), LastUsedSrc: "running", InUse: true},
			{ID: "image:node", Name: "node:22", Kind: scan.KindImage, Owner: "acme/web", Size: 2 * gib, Mount: "/", Ref: "node:22", Tags: []string{"node:22"}, LastUsed: hoursAgo(150), LastUsedSrc: "history"},
			{ID: "image:untagged", Name: "<none>", Kind: scan.KindImage, Owner: scan.OwnerUnknown, Size: 1200 << 20, Mount: "/", Ref: "sha256:0f1e2d3c4b5a", Dangling: true, LastUsed: hoursAgo(400), LastUsedSrc: "history"},
			{ID: "volume:r1", Name: "runner-r1-project-7-concurrent-0-cache-ab12", Kind: scan.KindVolume, Owner: "acme/android-app", Size: 2100 << 20, Mount: "/", Ref: "runner-r1-project-7-concurrent-0-cache-ab12",
				Labels: "project.id=7", LastUsed: hoursAgo(220), LastUsedSrc: "history"},
		},
		Agent:     &scan.Agent{Version: "0.1.0", ConfigSource: "server", ConfigSHA: "3f2a9c0d41", Mode: "auto"},
		LastCheck: &scan.LastCheck{Time: now.Add(-3 * time.Minute), Result: "evicted", Detail: "freed 6.0 GiB"},
		LastApply: &scan.LastApply{Time: hoursAgo(5), Done: 2, FreedBytes: 6 * gib, Actions: []string{"evict go-build (files idle 7d): 3.0 GiB", "evict runner-builds/r-ci-1/1/acme/web: 2.0 GiB"}},
	}
}

func sampleCI2() *scan.Snapshot {
	return &scan.Snapshot{
		SchemaVersion: scan.SchemaVersion, Time: now, ReceivedAt: now, Host: "ci-2",
		Disks: []scan.Disk{{Mount: "/", FS: "ext4", Size: 200e9, Used: 80e9, Free: 120e9, Burst: 2e9}},
		Items: []scan.Item{
			{ID: "dir:/var/lib/ci-cache/node", Name: "node-cache", Kind: scan.KindDir, Sub: "job-cache", Owner: "acme/web", Size: 3 << 30, Mount: "/", Path: "/var/lib/ci-cache/node", LastUsed: hoursAgo(20), LastUsedSrc: "mtime"},
		},
		Agent: &scan.Agent{Version: "0.1.0", ConfigSource: "server", ConfigSHA: "3f2a9c0d41", Mode: "auto"},
	}
}

func sampleHosts(t *testing.T) (*insight.Host, *insight.Host) {
	t.Helper()
	cfg, err := config.Parse([]byte(sampleConfig), true)
	if err != nil {
		t.Fatal(err)
	}
	pts := map[string][]forecast.Point{"/": {
		{T: hoursAgo(8), V: 420e9}, {T: hoursAgo(6), V: 440e9}, {T: hoursAgo(4), V: 452e9}, {T: hoursAgo(2), V: 466e9}, {T: now, V: 480e9}}}
	h1 := insight.Compute(sampleCI1(), nil, nil, pts, nil, cfg, now, 0)
	h2 := insight.Compute(sampleCI2(), nil, nil, nil, nil, config.Default(), now, 0)
	return h1, h2
}

func renderSamples(t *testing.T) map[string][]byte {
	t.Helper()
	h1, h2 := sampleHosts(t)
	var host, fleet bytes.Buffer
	if err := HTML(&host, View{Snap: h1.Snap, Prev: h1.Prev, Week: h1.Week}, h1.Plan, h1.Target,
		Opts{Insight: h1, Links: true, GitLab: "https://gitlab.example.com", ServerVersion: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	sb, t1 := ciFixture()
	err := Fleet(&fleet, []*insight.Host{h1, h2}, nil, now, FleetOpts{
		ServerVersion: "0.1.0", Groups: []string{"ci"}, GitLab: "https://gitlab.example.com",
		CI:      []ci.HostData{sb, t1},
		Pools:   map[string][]string{"shell": {"runner-ci-1", "runner-ci-2"}},
		Prewarm: map[string][]string{"ci-1": {"docker.io/library/golang:1.24"}, "ci-2": {"node:22"}},
		Memo: []memo.Stats{
			{Project: "acme/api", Hits: 42, Misses: 9, SavedS: 3150, LastHit: hoursAgo(1)},
			{Project: "acme/web", Hits: 17, Misses: 11, SavedS: 640, LastHit: hoursAgo(3)},
		},
		BuildCache: []buildcache.ProtoStats{{Proto: "gradle", Hits: 310, Misses: 95, Puts: 120, Entries: 2400, Bytes: 5 << 30}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{"host.html": host.Bytes(), "fleet.html": fleet.Bytes()}
}

// TestWriteSamples renders docs/samples/host.html and docs/samples/fleet.html from synthetic fixtures. With -update it
// rewrites them; without it, it fails when a committed sample no longer matches what the code renders.
func TestWriteSamples(t *testing.T) {
	// The pages print times in the local zone; pin it so the samples do not depend on the machine.
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	got := renderSamples(t)
	again := renderSamples(t)
	dir := filepath.Join("..", "..", "docs", "samples")
	for name, body := range got {
		if !bytes.Equal(body, again[name]) {
			t.Fatalf("%s is not deterministic: two renders of the same fixture differ", name)
		}
		path := filepath.Join(dir, name)
		if *updateSamples {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, body, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (run: go test ./internal/report -run TestWriteSamples -update)", path, err)
		}
		if !bytes.Equal(want, body) {
			t.Errorf("%s is out of date (run: go test ./internal/report -run TestWriteSamples -update)", path)
		}
	}
}
