package fleet

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/your-moon/silo/internal/config"
)

// The fleet file for our two hosts must give each exactly the config its own
// examples/<host>.yaml gives today, apart from mode.
func TestExampleFleetEqualsHostFiles(t *testing.T) {
	fl, err := Load("../../examples/fleet.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for host, file := range map[string]string{
		"ci-1": "../../examples/ci-1.yaml",
		"ci-2": "../../examples/ci-2.yaml",
	} {
		want, err := config.Load(file)
		if err != nil {
			t.Fatal(err)
		}
		res, err := fl.Resolve(host)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if !res.Listed {
			t.Fatalf("%s is not listed in examples/fleet.yaml", host)
		}
		if res.Cfg.Mode != config.ModeAuto {
			t.Errorf("%s: mode %q, want auto", host, res.Cfg.Mode)
		}
		got := *res.Cfg
		got.Mode = ""
		// the keys phase B added: the effective config is otherwise today's
		if host == "ci-1" && (len(got.Guests) != 1 || got.Guests[0].Host != "ci-2") {
			t.Errorf("%s guests: %+v", host, got.Guests)
		}
		if len(got.Services) != 4 {
			t.Errorf("%s services: %d, want the four shared ones", host, len(got.Services))
		}
		got.Guests, got.Services = nil, nil
		if want.Mode != "" {
			t.Fatalf("%s: the host file sets a mode", file)
		}
		if !reflect.DeepEqual(&got, want) {
			t.Errorf("%s: fleet.yaml and %s differ:\n fleet: %+v\n file:  %+v", host, file, got, *want)
		}
		if !strings.Contains(strings.Join(res.Groups, ","), "runners") {
			t.Errorf("%s: groups %v", host, res.Groups)
		}
	}
}

const mergeYAML = `
defaults:
  scan_interval: 15m
  alerts: {warn_pct: 85, crit_pct: 95}
  keep:
    - image: 'node:*'
  disks:
    - {mount: /, min_free: 10GiB}
  walk_workers: 2
groups:
  first:
    hosts: [a, b]
    scan_interval: 30m
    alerts: {crit_pct: 97}
    walk_workers: 3
  second:
    hosts: [a]
    scan_interval: 45m
    keep:
      - image: 'golang:*'
hosts:
  a:
    alerts: {days_full: 3}
    walk_workers: 8
  c:
    mode: auto
`

func TestMergeOrder(t *testing.T) {
	fl, err := Parse([]byte(mergeYAML))
	if err != nil {
		t.Fatal(err)
	}
	a, err := fl.Resolve("a")
	if err != nil {
		t.Fatal(err)
	}
	// defaults < first < second < host a
	if a.Cfg.ScanInterval != "45m" {
		t.Errorf("scan_interval %q: the later group must beat the earlier one and the defaults", a.Cfg.ScanInterval)
	}
	if a.Cfg.WalkWorkers != 8 {
		t.Errorf("walk_workers %d: the host entry must beat every group", a.Cfg.WalkWorkers)
	}
	if got := a.Cfg.Alerts; got.WarnPct != 85 || got.CritPct != 97 || got.DaysFull != 3 {
		t.Errorf("alerts %+v: maps merge key by key (defaults warn 85, group crit 97, host days 3)", got)
	}
	if len(a.Cfg.Keep) != 1 || a.Cfg.Keep[0].Image != "golang:*" {
		t.Errorf("keep %+v: a list replaces, it does not append", a.Cfg.Keep)
	}
	if len(a.Cfg.Disks) != 1 || a.Cfg.Disks[0].Mount != "/" {
		t.Errorf("disks %+v: untouched lists come from defaults", a.Cfg.Disks)
	}
	if strings.Join(a.Groups, ",") != "first,second" {
		t.Errorf("groups %v", a.Groups)
	}
	b, _ := fl.Resolve("b")
	if b.Cfg.ScanInterval != "30m" || b.Cfg.WalkWorkers != 3 || b.Cfg.Keep[0].Image != "node:*" {
		t.Errorf("b: %+v", b.Cfg)
	}
}

func TestGroupOrderIsFileOrderNotNameOrder(t *testing.T) {
	y := `
groups:
  zeta: {hosts: [h], scan_interval: 1h}
  alpha: {hosts: [h], scan_interval: 2h}
`
	fl, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := fl.Resolve("h")
	if r.Cfg.ScanInterval != "2h" {
		t.Errorf("scan_interval %q: alpha is listed last and must win", r.Cfg.ScanInterval)
	}
}

func TestMergeDoesNotAliasInputs(t *testing.T) {
	base := map[string]any{"m": map[string]any{"x": 1}, "l": []any{1}}
	over := map[string]any{"m": map[string]any{"y": 2}}
	out := Merge(base, over)
	out["m"].(map[string]any)["x"] = 99
	if base["m"].(map[string]any)["x"] != 1 {
		t.Fatal("Merge changed its input")
	}
}

func TestUnlistedHostIsObserve(t *testing.T) {
	fl, err := Parse([]byte(mergeYAML))
	if err != nil {
		t.Fatal(err)
	}
	r, err := fl.Resolve("never-heard-of")
	if err != nil {
		t.Fatal(err)
	}
	if r.Listed || r.Cfg.Mode != config.ModeObserve {
		t.Errorf("listed %v mode %q: a host the file does not name must be observe", r.Listed, r.Cfg.Mode)
	}
	if r.Cfg.WalkWorkers != 2 || r.Cfg.ScanInterval != "15m" {
		t.Errorf("an unlisted host still gets the defaults: %+v", r.Cfg)
	}
	// even when the defaults say auto, an unlisted host is observe
	fl, _ = Parse([]byte("defaults: {mode: auto}\nhosts: {x: {}}\n"))
	r, _ = fl.Resolve("y")
	if r.Cfg.Mode != config.ModeObserve {
		t.Errorf("defaults mode auto leaked to an unlisted host: %q", r.Cfg.Mode)
	}
	if x, _ := fl.Resolve("x"); x.Cfg.Mode != config.ModeAuto {
		t.Errorf("a listed host takes the defaults' mode: %q", x.Cfg.Mode)
	}
}

func TestResolveIsStable(t *testing.T) {
	fl, _ := Parse([]byte(mergeYAML))
	a1, _ := fl.Resolve("a")
	a2, _ := fl.Resolve("a")
	if a1.SHA256 != a2.SHA256 || string(a1.YAML) != string(a2.YAML) {
		t.Error("the same host must resolve to the same text and sha256")
	}
	c, _ := fl.Resolve("c")
	if c.SHA256 == a1.SHA256 {
		t.Error("different hosts must differ")
	}
}

func TestInvalidFleetIsRefused(t *testing.T) {
	for name, y := range map[string]string{
		"bad mode":        "hosts: {a: {mode: yolo}}",
		"unknown key":     "defaults: {scan_intervall: 15m}",
		"bad size":        "hosts: {a: {disks: [{mount: /, min_free: lots}]}}",
		"bad regex":       "defaults: {owners: [{match: '(', owner: x}]}",
		"group hosts not": "groups: {g: {hosts: nope}}",
		"groups not map":  "groups: [a]",
		"not yaml":        "defaults: [",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load("/no/such/fleet.yaml"); !os.IsNotExist(unwrap(err)) {
		t.Errorf("missing file: %v", err)
	}
}

func unwrap(err error) error {
	for {
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return err
		}
		err = u.Unwrap()
	}
}

func TestAlertRoutesParseAndValidate(t *testing.T) {
	fl, err := Parse([]byte(`
groups:
  ci: {hosts: [a, b]}
  edge: {hosts: [c]}
alerts:
  routes:
    - match: {group: ci, level: crit}
      webhook: https://chat.example/hook/x
    - match: {host: c}
      webhook: http://pager.example/p
    - webhook: http://all.example/
`))
	if err != nil {
		t.Fatal(err)
	}
	rs := fl.Routes()
	if len(rs) != 3 || rs[0].Match.Group != "ci" || rs[0].Match.Level != "crit" || rs[1].Match.Host != "c" || rs[2].Match.Group != "" {
		t.Fatalf("%+v", rs)
	}
	if g := fl.GroupsOf("b"); len(g) != 1 || g[0] != "ci" {
		t.Errorf("groups of b: %v", g)
	}
	if n := fl.GroupNames(); len(n) != 2 || n[0] != "ci" {
		t.Errorf("group names %v", n)
	}
	none, err := Parse([]byte("groups: {ci: {hosts: [a]}}\n"))
	if err != nil || len(none.Routes()) != 0 {
		t.Errorf("a file without routes must route nothing: %v %v", err, none)
	}
	for name, bad := range map[string]string{
		"no webhook":    "alerts: {routes: [{match: {level: crit}}]}",
		"bad scheme":    "alerts: {routes: [{webhook: ftp://x}]}",
		"bad level":     "alerts: {routes: [{match: {level: info}, webhook: http://x}]}",
		"unknown group": "alerts: {routes: [{match: {group: nope}, webhook: http://x}]}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestRunnerPoolsAreReadAndValidated(t *testing.T) {
	fl, err := Load("../../examples/fleet.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := fl.RunnerPools()["shell"]; !reflect.DeepEqual(got, []string{"ci-1-shared", "ci-2"}) {
		t.Errorf("examples/fleet.yaml pool: %v", got)
	}
	base := "defaults: {mode: observe}\nrunner_pools:\n"
	for name, c := range map[string]struct{ yaml, want string }{
		"a runner in two pools": {base + "  a: [r1, r2]\n  b: [r2]\n", `runner "r2" is in both "a" and "b"`},
		"an empty runner name":  {base + "  a: [\"\"]\n", "runner name is empty"},
		"an empty pool name":    {base + "  \"\": [r1]\n", "a pool needs a name"},
	} {
		if _, err := Parse([]byte(c.yaml)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	ok, err := Parse([]byte(base + "  a: [r1, r2]\n  b: [r3]\n"))
	if err != nil || len(ok.RunnerPools()) != 2 {
		t.Errorf("valid pools: %v %v", ok, err)
	}
	if none, err := Parse([]byte("defaults: {mode: observe}\n")); err != nil || len(none.RunnerPools()) != 0 {
		t.Errorf("no pools: %v %v", none, err)
	}
}

func TestGitlabURL(t *testing.T) {
	fl, err := Parse([]byte("gitlab_url: https://git.example.com/\ndefaults: {mode: observe}\n"))
	if err != nil || fl.GitlabURL() != "https://git.example.com" {
		t.Fatalf("GitlabURL = %q, %v", fl.GitlabURL(), err)
	}
	if fl, err := Parse([]byte("defaults: {mode: observe}\n")); err != nil || fl.GitlabURL() != "" {
		t.Fatalf("no gitlab_url: %q, %v", fl.GitlabURL(), err)
	}
	if _, err := Parse([]byte("gitlab_url: git.example.com\n")); err == nil {
		t.Fatal("a URL without a scheme must be refused")
	}
}

func TestAutoCancel(t *testing.T) {
	branches, names := []string{"main", "master", "dev", "develop", "release/*", "prod*"}, []string{"deploy", "release", "publish", "migrate"}
	for text, mode := range map[string]string{"defaults: {mode: observe}\n": "off", "auto_cancel:\n": "off", "auto_cancel: {}\n": "off", "auto_cancel: {mode: off}\n": "off",
		"auto_cancel: {mode: observe}\n": "observe", "auto_cancel: {mode: auto}\n": "auto"} {
		fl, err := Parse([]byte(text))
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		if c := fl.AutoCancel(); c.Mode != mode || !*c.SameCommitPushMR || !*c.SupersededMR || c.MinAgeSeconds != 10 ||
			!reflect.DeepEqual(c.ProtectBranches, branches) || !reflect.DeepEqual(c.ProtectJobs, names) {
			t.Errorf("%q: %+v", text, c)
		}
	}
	if c := (*Fleet)(nil).AutoCancel(); c.Mode != "off" || c.SupersededMR == nil {
		t.Errorf("no file: %+v", c)
	}
	fl, err := Parse([]byte("auto_cancel: {mode: auto, same_commit_push_and_mr: false, superseded_mr: false, protect_branches: [\"hotfix/*\"], protect_jobs: [], min_age_seconds: 45}\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := fl.AutoCancel()
	if *c.SameCommitPushMR || *c.SupersededMR || len(c.ProtectBranches) != 1 || len(c.ProtectJobs) != 0 || c.MinAgeSeconds != 45 {
		t.Errorf("%+v", c)
	}
	c.ProtectBranches[0], *c.SupersededMR = "x", true
	if c := fl.AutoCancel(); c.ProtectBranches[0] != "hotfix/*" || *c.SupersededMR {
		t.Errorf("a caller changed the file's own: %+v", c)
	}
	for text, want := range map[string]string{
		"auto_cancel: {mode: on}":                        "auto_cancel.mode",
		"auto_cancel: {mode: Auto}":                      "auto_cancel.mode",
		"auto_cancel: {mode: auto, protect_branch: [x]}": "protect_branch",
		"auto_cancel: {min_age_seconds: -1}":             "auto_cancel.min_age_seconds",
		"auto_cancel: {protect_branches: [\"rel[\"]}":    "auto_cancel.protect_branches",
		"auto_cancel: {protect_branches: [\"\"]}":        "auto_cancel.protect_branches",
		"auto_cancel: {protect_jobs: [\" \"]}":           "auto_cancel.protect_jobs",
		"defaults: {auto_cancel: {mode: auto}}":          "auto_cancel", // not a key of a host
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}
