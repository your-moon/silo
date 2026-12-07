package insight

import (
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/apply"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

const policyCfg = `
caches:
  - {name: host-tmp, path: /srv/ci/data/ci-cache/host-tmp/*, kind: job-cache, clean: true, exclude: '^(ci-go-cache-|android-)'}
  - {name: android, path: /srv/ci/data/ci-cache/host-tmp/android-*, kind: job-cache}
  - {name: measure, path: /srv/ci/data/measure-only, kind: job-cache}
  - {name: sandboxed, path: /srv/ro/*, kind: job-cache, clean: true}
services:
  - {name: athens, host: h, path: /srv/ci/data/ci-cache/athens, kind: proxy}
keep:
  - {path: '/srv/ci/data/ci-cache/host-tmp/kept'}
`

func policyHour(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }

func dirIt(name, path string, size int64, idleH int) scan.Item {
	return scan.Item{ID: "dir:" + path, Name: name, Kind: scan.KindDir, Sub: "job-cache", Owner: "ci-shared", Path: path, Mount: "/srv/ci/data",
		Size: size << 30, LastUsed: policyHour(idleH)}
}

// The page's plan must be the plan apply would act on. Every item below is one apply refuses, so none may
// appear in what the page lists as picked, however big or idle it is; only the plain clean cache may.
func TestPagePlanNeverPicksWhatApplyRefuses(t *testing.T) {
	cfg, err := config.Parse([]byte(policyCfg), true)
	if err != nil {
		t.Fatal(err)
	}
	vol := func(name string) scan.Item {
		return scan.Item{ID: "volume:" + name, Name: name, Kind: scan.KindVolume, Ref: name, Owner: "ci-shared", Mount: "/srv/ci/data",
			Size: 3 << 30, LastUsed: policyHour(24 * 30), Dangling: true}
	}
	items := []scan.Item{
		dirIt("android-home", "/srv/ci/data/ci-cache/host-tmp/android-home", 30, 24*30), // excluded child of a clean glob
		dirIt("measure", "/srv/ci/data/measure-only", 30, 24*30),                        // measure only entry
		dirIt("sandboxed", "/srv/ro/x", 30, 24*30),                                      // clean, but its root is read only for the unit
		dirIt("athens", "/srv/ci/data/ci-cache/athens", 30, 24*30),                      // a service
		dirIt("kept", "/srv/ci/data/ci-cache/host-tmp/kept", 30, 24*30),                 // keep rule
		dirIt("recent", "/srv/ci/data/ci-cache/host-tmp/recent", 30, 0),                 // protect-recent
		dirIt("gradle", "/srv/ci/data/ci-cache/host-tmp/gradle-home", 5, 24*30),         // the one plain clean cache
		vol("trivy-cache"), // a named volume that may hold data
		vol("runner-tok-project-9-concurrent-0-cache-abc"), // a runner cache volume: allowed
	}
	items[3].Service, items[3].Owner = "athens", config.ServiceOwner // the scan marks a service's directory
	cur := &scan.Snapshot{SchemaVersion: 1, Host: "h", Time: now,
		Disks: []scan.Disk{{Mount: "/srv/ci/data", Size: 238 << 30, Used: 230 << 30, Free: 8 << 30}},
		Items: items,
		Agent: &scan.Agent{SandboxProblems: []string{apply.SandboxProblem("/srv/ro")}}}
	h := Compute(cur, nil, nil, nil, nil, cfg, now, 0)
	dp := h.Plan.Disks[0]
	if !dp.Over {
		t.Fatalf("the disk must be below its reserve for the test to mean anything: %+v", dp.Headroom)
	}
	got := map[string]bool{}
	for _, c := range dp.Picked {
		got[c.Item.Name] = true
	}
	for _, refused := range []string{"android-home", "measure", "sandboxed", "athens", "kept", "recent", "trivy-cache"} {
		if got[refused] {
			t.Errorf("the page would evict %s, apply refuses it", refused)
		}
	}
	for _, allowed := range []string{"gradle", "runner-tok-project-9-concurrent-0-cache-abc"} {
		if !got[allowed] {
			t.Errorf("%s is evictable and must be offered (picked: %v)", allowed, got)
		}
	}
	reasons := map[string]string{}
	for _, e := range dp.Protected {
		reasons[e.Item.Name] = e.Reason
	}
	for name, want := range map[string]string{
		"android-home": "measure only", "measure": "measure only", "sandboxed": "not in the sandbox", "athens": "shared service",
		"kept": "keep rule", "recent": "protect-recent", "trivy-cache": "named volume",
	} {
		if !strings.Contains(reasons[name], want) {
			t.Errorf("%s protected as %q, want a reason containing %q", name, reasons[name], want)
		}
	}
}

// The page and apply build the plan with the same function, so the same snapshot gives the same picks.
func TestPageAndApplyPolicyAgree(t *testing.T) {
	cfg, _ := config.Parse([]byte(policyCfg), true)
	pol := apply.NewPolicy(cfg, nil)
	for _, it := range []scan.Item{
		dirIt("android-home", "/srv/ci/data/ci-cache/host-tmp/android-home", 30, 24*30),
		dirIt("gradle", "/srv/ci/data/ci-cache/host-tmp/gradle-home", 5, 24*30),
	} {
		o := pol.Options(plan.Options{ProtectRecent: 2 * time.Hour, Now: now})
		page := plan.ProtectReason(it, o) == ""
		if page != pol.Allowed(it.Path) {
			t.Errorf("%s: page says evictable=%v, apply policy says %v", it.Name, page, pol.Allowed(it.Path))
		}
	}
}
