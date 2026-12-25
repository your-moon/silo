package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, y string) *Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "l.yaml")
	os.WriteFile(p, []byte(y), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestKeepGlobs(t *testing.T) {
	c := load(t, "keep:\n  - image: 'node:*'\n  - image: 'mcr.microsoft.com/playwright:*'\n  - volume: 'pg-*'\n")
	for name, want := range map[string]bool{
		"node:22": true, "docker.io/library/node:22-alpine": true, "mcr.microsoft.com/playwright:v1.50-jammy": true,
		"mynode:22": false, "golang:1.25": false, "node": false,
	} {
		if got := c.Keeps("image", name); got != want {
			t.Errorf("Keeps(image,%q) = %v", name, got)
		}
	}
	if !c.Keeps("volume", "pg-data") || c.Keeps("volume", "node:22") || c.Keeps("path", "pg-data") {
		t.Error("kinds must not leak into each other")
	}
}

func TestOwnerRulesFirstMatchAndKind(t *testing.T) {
	c := load(t, "owners:\n  - match: 'team-b'\n    owner: team-b\n  - kind: buildcache\n    match: '.'\n    owner: shared\n")
	if o, ok := c.OwnerFor("dir", "/var/lib/team-b-ci/x"); !ok || o != "team-b" {
		t.Errorf("owner = %q %v", o, ok)
	}
	if o, _ := c.OwnerFor("buildcache", "abc"); o != "shared" {
		t.Errorf("owner = %q", o)
	}
	if _, ok := c.OwnerFor("image", "abc"); ok {
		t.Error("buildcache rule must not match images")
	}
}

func TestBadRegexRejectedAndDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "l.yaml")
	os.WriteFile(p, []byte("owners:\n  - match: '('\n    owner: x\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Error("want error")
	}
	d := Default()
	if !d.DockerEnabled() || d.DockerCmd()[0] != "docker" {
		t.Error("defaults")
	}
	if load(t, "docker: false\ndocker_command: 'sudo -n docker'\n").DockerEnabled() {
		t.Error("docker: false ignored")
	}
}

func TestBudgetsParseAndDefault(t *testing.T) {
	c := load(t, "budgets:\n  - {owner: team-b, max: 30GiB}\n  - {owner: '*', max: 15GiB}\n")
	b, ok := BudgetFor(c.Budgets, "team-b")
	if !ok || b.Bytes != 30<<30 {
		t.Fatalf("team-b %+v", b)
	}
	b, ok = BudgetFor(c.Budgets, "other")
	if !ok || b.Bytes != 15<<30 {
		t.Fatalf("default %+v", b)
	}
	if _, ok := BudgetFor(nil, "x"); ok {
		t.Fatal("no budgets must give none")
	}
	p := filepath.Join(t.TempDir(), "bad.yaml")
	os.WriteFile(p, []byte("budgets:\n  - {owner: a, max: lots}\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatal("bad size accepted")
	}
}

func TestWalkSettings(t *testing.T) {
	d := t.TempDir()
	p := d + "/c.yaml"
	os.WriteFile(p, []byte("caches:\n  - {name: a, path: /x, every: 6h}\n  - {name: b, path: /y}\n"), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Caches[0].EveryDur != 6*time.Hour || c.Caches[1].EveryDur != 0 {
		t.Fatalf("%+v", c.Caches)
	}
	if c.Walkers() != 4 || c.IOPressureLimit() != 20 || c.WalkBudgetDur() != 3*time.Minute {
		t.Fatal("defaults")
	}
	os.WriteFile(p, []byte("caches:\n  - {name: a, path: /x, every: soon}\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatal("bad every must fail")
	}
}

func TestCleanPathsAndRoots(t *testing.T) {
	c := load(t, `caches:
  - {name: a, path: /var/lib/ci-cache/*, clean: true}
  - {name: b, path: /var/lib/team-b-cargo-home, clean: true}
  - {name: c, path: /home/gitlab-runner/.cache/*, clean: true}
  - {name: d, path: /home/gitlab-runner/builds/*, clean: true}
  - {name: dup, path: /var/lib/ci-cache/x-*, clean: true}
  - {name: measure, path: /srv/ci/data/ci-2*.qcow2}
  - {name: proxy, path: /srv/ci/data/ci-cache/athens, kind: proxy}
  - {name: bk, path: /srv/ci/data/buildkit, kind: build-cache, clean: true}
`)
	if got, want := strings.Join(c.CleanPaths(), " "), "/var/lib/ci-cache/* /var/lib/team-b-cargo-home /home/gitlab-runner/.cache/* /home/gitlab-runner/builds/* /var/lib/ci-cache/x-*"; got != want {
		t.Fatalf("clean paths:\n got %s\nwant %s", got, want)
	}
	want := "/home/gitlab-runner/.cache /home/gitlab-runner/builds /var/lib/ci-cache /var/lib/team-b-cargo-home"
	if got := strings.Join(c.CleanRoots(), " "); got != want {
		t.Fatalf("roots:\n got %s\nwant %s", got, want)
	}
	if len(Default().CleanRoots()) != 0 || len(Default().CleanPaths()) != 0 {
		t.Fatal("no clean entry means nothing may be touched")
	}
}

func TestApplyVolumesCompile(t *testing.T) {
	c := load(t, "apply:\n  volumes: ['^scratch_', 'tmp$']\n")
	if len(c.VolumeRegexes()) != 2 || !c.VolumeRegexes()[0].MatchString("scratch_a") {
		t.Fatal("apply.volumes not compiled")
	}
	p := filepath.Join(t.TempDir(), "l.yaml")
	os.WriteFile(p, []byte("apply:\n  volumes: ['(']\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatal("a bad regex must fail the load")
	}
}

func TestMinFreeDefaultsAndOverride(t *testing.T) {
	c := load(t, "disks:\n  - {mount: /, min_free: 12GiB}\n")
	if got := c.MinFree("/", 100<<30); got != 12<<30 {
		t.Errorf("configured: %d", got)
	}
	if got := c.MinFree("/data", 100<<30); got != 10<<30 {
		t.Errorf("small disk default: %d", got)
	}
	if got := c.MinFree("/data", 1000<<30); got != 50<<30 {
		t.Errorf("5%% of a big disk: %d", got)
	}
}

func TestEvictModes(t *testing.T) {
	c := load(t, "caches:\n  - {path: /v/tmp/*, clean: true, evict: files, evict_match: '^ci-go-cache-'}\n  - {path: /v/ci, clean: true, evict: children}\n  - {path: /v/g, clean: true}\n")
	for path, want := range map[string]string{"/v/tmp/ci-go-cache-a": "files", "/v/tmp/gradle": "whole"} {
		if got := c.Caches[0].EvictFor(path); got != want {
			t.Errorf("EvictFor(%s) = %s want %s", path, got, want)
		}
	}
	if c.Caches[1].EvictFor("/v/ci") != "children" || c.Caches[2].EvictFor("/v/g") != "whole" {
		t.Error("plain entries")
	}
}

func TestEvictNeedsCleanAndKnownMode(t *testing.T) {
	for _, y := range []string{"caches:\n  - {path: /a, evict: files}\n", "caches:\n  - {path: /a, clean: true, evict: some}\n", "disks:\n  - {mount: /, min_free: nope}\n"} {
		p := filepath.Join(t.TempDir(), "l.yaml")
		os.WriteFile(p, []byte(y), 0o644)
		if _, err := Load(p); err == nil {
			t.Errorf("accepted %q", y)
		}
	}
}

func TestWeightOverride(t *testing.T) {
	c := load(t, "weights:\n  proxy: 3\n")
	if c.Weight("proxy") != 3 || c.Weight("cache") != 4 || c.Weight("checkout") != 0.5 {
		t.Error("weights")
	}
}

func TestExcludeDropsMatchesAndBlocksApply(t *testing.T) {
	c := load(t, "caches:\n  - {path: /v/ci/*, clean: true, exclude: '^ci-go-cache-'}\n  - {path: /v/ci/ci-go-cache-*/build, clean: true, evict: files}\n")
	if !c.Caches[0].Excludes("/v/ci/ci-go-cache-1005") || c.Caches[0].Excludes("/v/ci/gradle-home") {
		t.Fatal("Excludes")
	}
	if !c.Excluded("/v/ci/ci-go-cache-1005") {
		t.Fatal("the whole go cache (with mod/) must not be removable through the broad glob")
	}
	if c.Excluded("/v/ci/ci-go-cache-1005/build") || c.Excluded("/v/ci/node-cache") {
		t.Fatal("build/ and other caches stay allowed")
	}
	p := filepath.Join(t.TempDir(), "l.yaml")
	os.WriteFile(p, []byte("caches:\n  - {path: /a/*, exclude: '('}\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatal("bad exclude regex accepted")
	}
}

func TestModeValues(t *testing.T) {
	for _, m := range []string{"", "auto", "observe", "paused"} {
		c, err := Parse([]byte("mode: "+m+"\n"), true)
		if err != nil {
			t.Fatalf("mode %q: %v", m, err)
		}
		want := m
		if m == "" {
			want = ModeAuto
		}
		if c.EffectiveMode() != want {
			t.Errorf("mode %q -> %q", m, c.EffectiveMode())
		}
	}
	for _, m := range []string{"Auto", "pause", "off", "dry-run"} {
		if _, err := Parse([]byte("mode: "+m+"\n"), true); err == nil {
			t.Errorf("mode %q accepted", m)
		}
	}
	if Default().EffectiveMode() != ModeAuto {
		t.Error("the default mode must be auto")
	}
}

func TestParseStrictRejectsUnknownKeysLooseDoesNot(t *testing.T) {
	if _, err := Parse([]byte("scan_intervall: 5m\n"), true); err == nil {
		t.Error("strict accepted an unknown key")
	}
	if _, err := Parse([]byte("scan_intervall: 5m\n"), false); err != nil {
		t.Errorf("a local silo.yaml with an unknown key keeps loading: %v", err)
	}
}

func TestServicesAndGuestsParse(t *testing.T) {
	c := load(t, `
guests:
  - {disk: /srv/ci/data/g.img, host: ci-2}
vm_uuid: ABC-123
services:
  - {name: mirror, host: sb, path: /srv/ci/data/ci-cache/registry-mirror, kind: mirror, serves: [runners]}
  - {name: bk, host: sb, container: buildx_state, kind: buildkit, serves: [sb, ci-2]}
caches:
  - {name: mirror, path: /srv/ci/data/ci-cache/registry-mirror, kind: proxy}
  - {name: tmp, path: /srv/ci/data/ci-cache/host-tmp/*, clean: true}
`)
	if len(c.Guests) != 1 || c.Guests[0].Host != "ci-2" || c.GuestHeadroomOn() || c.VMUUID != "ABC-123" {
		t.Fatalf("%+v", c)
	}
	if s, ok := c.ServiceAt("/srv/ci/data/ci-cache/registry-mirror/blobs/x"); !ok || s.Name != "mirror" {
		t.Error("a path under the service is the service")
	}
	if _, ok := c.ServiceAt("/srv/ci/data/ci-cache/registry-mirror2"); ok {
		t.Error("a sibling with the same prefix is not the service")
	}
	if !c.Excluded("/srv/ci/data/ci-cache/registry-mirror") {
		t.Error("apply must refuse a service path")
	}
	if got := c.ServicesOn("sb"); len(got) != 2 {
		t.Errorf("services on sb: %v", got)
	}
	if got := c.ServiceCaches("sb"); len(got) != 0 {
		t.Errorf("the mirror has a caches: entry and the buildkit one is a container: nothing to add, got %+v", got)
	}
	off := load(t, "guest_headroom: false\n")
	if off.GuestHeadroomOn() {
		t.Error("guest_headroom: false")
	}
}

func TestServiceWithoutCacheEntryGetsAMeasureOnlyOne(t *testing.T) {
	c := load(t, `
services:
  - {name: athens, host: sb, path: /srv/ci/data/ci-cache/athens, kind: proxy}
  - {name: bk, host: sb, path: /srv/ci/data/buildkit, kind: buildkit}
  - {name: elsewhere, host: other, path: /srv/x, kind: proxy}
`)
	got := c.ServiceCaches("sb")
	if len(got) != 2 || got[0].Clean || got[1].Clean || got[1].Kind != "build-cache" || got[1].EveryDur != 6*time.Hour || got[0].EveryDur != time.Hour {
		t.Fatalf("%+v", got)
	}
	if len(c.CleanPaths()) != 0 {
		t.Error("a service is never a clean path")
	}
}

func TestBadServicesAndGuestsRefused(t *testing.T) {
	for name, y := range map[string]string{
		"no host":        "services: [{name: a, path: /x/y, kind: proxy}]",
		"bad kind":       "services: [{name: a, host: h, path: /x/y, kind: cdn}]",
		"both":           "services: [{name: a, host: h, path: /x/y, container: c, kind: proxy}]",
		"neither":        "services: [{name: a, host: h, kind: proxy}]",
		"relative":       "services: [{name: a, host: h, path: x/y, kind: proxy}]",
		"duplicate":      "services: [{name: a, host: h, path: /x/y, kind: proxy}, {name: a, host: h, path: /x/z, kind: proxy}]",
		"empty serves":   "services: [{name: a, host: h, path: /x/y, kind: proxy, serves: ['']}]",
		"under clean":    "caches: [{name: c, path: /x/*, clean: true}]\nservices: [{name: a, host: h, path: /x/y, kind: proxy}]",
		"guest no host":  "guests: [{disk: /srv/ci/data/g.img}]",
		"guest relative": "guests: [{disk: g.img, host: h}]",
	} {
		p := filepath.Join(t.TempDir(), "l.yaml")
		os.WriteFile(p, []byte(y), 0o644)
		if _, err := Load(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPrewarmImagesAreKeptAndValidated(t *testing.T) {
	c, err := Parse([]byte("prewarm:\n  images: [docker.io/library/golang:1.24, 'registry.example.com/ci/base:2']\n  when: idle\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"golang:1.24", "docker.io/library/golang:1.24", "library/golang:1.24", "registry.example.com/ci/base:2"} {
		if !c.Keeps("image", name) {
			t.Errorf("%s: a pre-warmed image must be kept", name)
		}
	}
	if c.Keeps("image", "golang:1.23") || c.Keeps("volume", "golang:1.24") {
		t.Error("another tag or kind is not kept")
	}
	for _, bad := range []string{"prewarm:\n  when: always\n", "prewarm:\n  images: ['has space']\n"} {
		if _, err := Parse([]byte(bad), true); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if def := Default(); len(def.Prewarm.Images) != 0 {
		t.Error("default must pull nothing")
	}
}

func TestNormalizeImage(t *testing.T) {
	for in, want := range map[string]string{"golang": "golang:latest", "docker.io/library/golang:1.24": "golang:1.24",
		"reg:5000/app": "reg:5000/app:latest", "alpine@sha256:ab": "alpine@sha256:ab", "index.docker.io/library/node:22": "node:22"} {
		if got := NormalizeImage(in); got != want {
			t.Errorf("%s -> %s want %s", in, got, want)
		}
	}
}

func TestBuildCacheIsACleanFilesCacheItemNarrowedByTheLocalFile(t *testing.T) {
	yml := []byte("build_cache: {dir: /var/lib/silo/pool/buildcache, max_entry: 50MiB}\n")
	srv, err := Parse(yml, true)
	if err != nil {
		t.Fatal(err)
	}
	if srv.BuildCacheMaxEntry() != 50<<20 {
		t.Fatalf("max entry %d", srv.BuildCacheMaxEntry())
	}
	if len(srv.Caches) != 1 || srv.Caches[0].Path != "/var/lib/silo/pool/buildcache" || !srv.Caches[0].Clean || srv.Caches[0].Evict != EvictFiles || srv.Caches[0].Kind != "job-cache" {
		t.Fatalf("caches %+v", srv.Caches)
	}
	if got := srv.CleanRoots(); len(got) != 1 || got[0] != "/var/lib/silo/pool/buildcache" {
		t.Fatalf("clean roots %v", got)
	}
	// a second compile (Narrow does one) adds nothing
	local, _ := Parse(yml, true)
	narrowed, notes := Narrow(local, srv)
	if len(narrowed.Caches) != 1 || !narrowed.Caches[0].Clean || len(notes) != 0 {
		t.Fatalf("narrowed %+v notes %v", narrowed.Caches, notes)
	}
	// a local file that does not list the directory keeps the store measure only
	narrowed, notes = Narrow(Default(), srv)
	if narrowed.Caches[0].Clean || len(notes) != 2 { // the clean note and the build_cache (local-only) note
		t.Fatalf("local without the dir: clean %v notes %v", narrowed.Caches[0].Clean, notes)
	}
	// the cache entry the file lists itself wins over the synthesized one
	own, err := Parse([]byte("build_cache: {dir: /x/bc}\ncaches:\n  - {name: mine, path: /x/bc, clean: true}\n"), true)
	if err != nil || len(own.Caches) != 1 || own.Caches[0].Name != "mine" || own.Caches[0].Evict != "" {
		t.Fatalf("own %+v %v", own.Caches, err)
	}
	for _, bad := range []string{"build_cache: {dir: relative}", "build_cache: {dir: /}", "build_cache: {dir: /x, max_entry: lots}", "build_cache: {max_entry: 1MiB}",
		"build_cache: {dir: /x, max_size: lots}", "build_cache: {dir: /x, max_size: 50}", "build_cache: {dir: /x, max_size: -5GiB}", "build_cache: {dir: /x, max_sise: 5GiB}"} {
		if _, err := Parse([]byte(bad), true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBuildCacheMaxSizeIsOffUnlessSet(t *testing.T) {
	for y, want := range map[string]int64{
		"mode: observe\n":                           0,
		"build_cache: {dir: /x}\n":                  0,
		"build_cache: {dir: /x, max_size: 0B}\n":    0,
		"build_cache: {dir: /x, max_size: 50GiB}\n": 50 << 30,
	} {
		c, err := Parse([]byte(y), true)
		if err != nil {
			t.Fatalf("%q: %v", y, err)
		}
		if got := c.BuildCacheMaxSize(); got != want {
			t.Errorf("%q: %d, want %d", y, got, want)
		}
	}
}

func TestGradleROCacheConfig(t *testing.T) {
	c, err := Parse([]byte("gradle_ro_cache: {from: ['/var/lib/ci-cache/gradle-home-*'], to: /var/lib/ci-cache/gradle-ro}\ncaches:\n  - {path: /var/lib/ci-cache/x, clean: true}\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.CleanRoots(); len(got) != 2 || got[0] != "/var/lib/ci-cache/gradle-ro" || got[1] != "/var/lib/ci-cache/x" {
		t.Fatalf("the apply unit must be able to write the target: %v", got)
	}
	for _, bad := range []string{"gradle_ro_cache: {from: [/a/*], to: rel}", "gradle_ro_cache: {to: /ro}", "gradle_ro_cache: {from: [rel/*], to: /ro}"} {
		if _, err := Parse([]byte(bad), true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
