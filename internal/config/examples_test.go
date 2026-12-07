package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExamplesLoad(t *testing.T) {
	for _, f := range []string{"../../examples/ci-1.yaml", "../../examples/ci-2.yaml"} {
		c, err := Load(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, n := range []struct{ kind, name, want string }{
			{"volume", "cachesvc-minio-data", "team-b"},
			{"volume", "staff-bun-cache", "acme/billing"},
			{"volume", "trivy-cache", "ci-shared"},
			{"image", "rust:1.88-bookworm", "ci-shared"},
			{"volume", "shop_shop_dev_db_data", "acme/shop"},
		} {
			if o, ok := c.OwnerFor(n.kind, "", n.name, ""); !ok || o != n.want {
				t.Errorf("%s %s %s -> %q, want %q", f, n.kind, n.name, o, n.want)
			}
		}
		if len(c.Apply.Volumes) != 0 {
			t.Errorf("%s: apply.volumes must stay empty (buildx builder state is in use)", f)
		}
	}
}

// The clean: true set is a safety decision per host: pin it.
func TestExamplesCleanSet(t *testing.T) {
	for f, want := range map[string]string{
		"../../examples/ci-2.yaml": "ci-cache go-mod team-b-ci team-b-cargo-home runner-home-cache runner-builds",
		// proxies are served live, buildkit/KVM disk/swap are measure-only
		"../../examples/ci-1.yaml": "host-tmp go-build go-mod go-lint go-mod-aside runner-home-cache runner-builds",
	} {
		c, err := Load(f)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ch := range c.Caches {
			if ch.Clean {
				got = append(got, ch.Name)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s clean entries:\n got %s\nwant %s", f, strings.Join(got, " "), want)
		}
	}
	c, _ := Load("../../examples/ci-2.yaml")
	if got, want := strings.Join(c.CleanRoots(), " "), "/home/gitlab-runner/.cache /home/gitlab-runner/builds /var/lib/ci-cache /var/lib/team-b-cargo-home /var/lib/team-b-ci"; got != want {
		t.Errorf("ci-2 roots:\n got %s\nwant %s", got, want)
	}
	c, _ = Load("../../examples/ci-1.yaml")
	if got, want := strings.Join(c.CleanRoots(), " "), "/home/gitlab-runner/.cache /home/gitlab-runner/builds /srv/ci/data/ci-cache/host-tmp"; got != want {
		t.Errorf("ci-1 roots:\n got %s\nwant %s", got, want)
	}
	// The Go module cache must never be evicted by file (read-only files, mtime never refreshed): only
	// build/ is in files mode, and the whole ci-go-cache-* dir is never removable through the broad glob.
	for f, root := range map[string]string{"../../examples/ci-2.yaml": "/var/lib/ci-cache", "../../examples/ci-1.yaml": "/srv/ci/data/ci-cache/host-tmp"} {
		c, _ := Load(f)
		for _, a := range []string{"/android-sdk", "/android-home"} {
			if !c.Excluded(root + a) {
				t.Errorf("%s: %s is removable (read-only use, debug keystore)", f, a)
			}
		}
		if !c.Excluded(root + "/ci-go-cache-1005") {
			t.Errorf("%s: whole go cache dir is removable", f)
		}
		for _, ch := range c.Caches {
			for _, sub := range []string{"mod", "lint", "bin"} {
				if ok, _ := filepath.Match(ch.Path, root+"/ci-go-cache-1005/"+sub); ok && ch.EvictFor(root+"/ci-go-cache-1005/"+sub) != EvictWhole {
					t.Errorf("%s: %s/%s is in %s mode", f, ch.Name, sub, ch.EvictFor(root+"/ci-go-cache-1005/"+sub))
				}
			}
			if ok, _ := filepath.Match(ch.Path, root+"/ci-go-cache-1005/bin"); ok && ch.Clean {
				t.Errorf("%s: go bin/ (installed tools) must stay measure-only", f)
			}
		}
	}
	// Installed tools are only read, so they always look idle: never removable.
	c, _ = Load("../../examples/ci-2.yaml")
	for _, b := range []string{"/var/lib/team-b-ci/bin", "/var/lib/team-b-cargo-home/bin"} {
		inClean := false
		for _, pat := range c.CleanPaths() {
			if ok, _ := filepath.Match(pat, b); ok {
				inClean = true
			}
		}
		if inClean && !c.Excluded(b) {
			t.Errorf("ci-2: %s is removable", b)
		}
	}
}

// Runner checkouts are evicted as git checkouts (a directory with .git at any depth), never by direct child:
// builds/<token>/<slot>/<namespace...>/<project> nests, so a child is a whole slot.
func TestExamplesRunnerBuildsEvictCheckouts(t *testing.T) {
	for _, f := range []string{"../../examples/ci-1.yaml", "../../examples/ci-2.yaml"} {
		c, err := Load(f)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, ch := range c.Caches {
			if ch.Name == "runner-builds" {
				found = true
				if got := ch.EvictFor("/home/gitlab-runner/builds/tok"); got != EvictCheckouts {
					t.Errorf("%s: runner-builds evicts by %s, want checkouts", f, got)
				}
			}
		}
		if !found {
			t.Errorf("%s: no runner-builds entry", f)
		}
	}
}

// ci-2's /tmp/ci-go-cache-*/build is ci-1's directory shared over virtiofs: only
// ci-1 manages it, so ci-2 must have no entry and no clean path that can reach it.
func TestExamplesTeam1DoesNotManageTheSharedGoBuildCache(t *testing.T) {
	const build = "/var/lib/ci-cache/ci-go-cache-1005/build"
	team, err := Load("../../examples/ci-2.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range team.Caches {
		if ok, _ := filepath.Match(ch.Path, build); ok && ch.Clean && !ch.Excludes(build) {
			t.Errorf("ci-2 entry %s (%s) reaches the shared go build cache", ch.Name, ch.Path)
		}
	}
	for _, pat := range team.CleanPaths() {
		if ok, _ := filepath.Match(pat, build); ok && !team.Excluded(build) {
			t.Errorf("ci-2 clean path %s reaches %s", pat, build)
		}
	}
	strong, err := Load("../../examples/ci-1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var evict string
	for _, ch := range strong.Caches {
		if ok, _ := filepath.Match(ch.Path, "/srv/ci/data/ci-cache/host-tmp/ci-go-cache-996/build"); ok && ch.Clean {
			evict = ch.EvictFor("/srv/ci/data/ci-cache/host-tmp/ci-go-cache-996/build")
		}
	}
	if evict != EvictFiles {
		t.Errorf("ci-1 must keep managing its go build cache by file, got %q", evict)
	}
}

// Swap lives on its own disk: measure only (no clean: true), kept by the keep rules.
func TestExamplesSwapPath(t *testing.T) {
	for _, f := range []string{"../../examples/ci-1.yaml", "../../examples/fleet.yaml"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(s, "/srv/ci/data/swapfile") || !strings.Contains(s, "path: /swapfile-sda") || !strings.Contains(s, "path: '/swapfile-sda'") {
			t.Errorf("%s: kvm-swap must measure and keep /swapfile-sda", f)
		}
	}
	c, err := Load("../../examples/ci-1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range c.Caches {
		if ch.Name == "kvm-swap" && (ch.Path != "/swapfile-sda" || ch.Clean) {
			t.Errorf("kvm-swap %+v", ch)
		}
	}
}
