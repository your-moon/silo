package apply

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/scan"
)

func TestDecide(t *testing.T) {
	for _, c := range []struct {
		mode            string
		yes             bool
		paused, confirm bool
		messageContains string
	}{
		{config.ModeAuto, true, false, true, ""},
		{config.ModeAuto, false, false, false, ""},
		{"", true, false, true, ""},
		{config.ModeObserve, true, false, false, "observe"},
		{config.ModeObserve, false, false, false, "observe"},
		{config.ModePaused, true, true, false, "paused"},
		{config.ModePaused, false, true, false, "paused"},
	} {
		d := Decide(c.mode, c.yes)
		if d.Paused != c.paused || d.Confirm != c.confirm || !strings.Contains(d.Message, c.messageContains) {
			t.Errorf("Decide(%q, %v) = %+v", c.mode, c.yes, d)
		}
	}
}

func mixedActions() []Action {
	return []Action{
		{Kind: scan.KindVolume, Item: scan.Item{Name: "v", Ref: "v"}, Reclaim: 10},
		{Kind: scan.KindImage, Item: scan.Item{Name: "i", Ref: "i:1"}, Reclaim: 10},
		{Kind: scan.KindDir, Item: scan.Item{Name: "d", Path: "/var/lib/x/d"}, Reclaim: 10},
		{Kind: scan.KindDir, Item: scan.Item{Name: "e", Path: "/var/lib/x/e", Evict: config.EvictFiles}, Cutoff: 24 * time.Hour, Reclaim: 10},
		{Kind: scan.KindBuildCache, Item: scan.Item{Name: "b"}, Hours: 24, Reclaim: 10},
	}
}

// Observe and paused must never reach the executor, whatever else is set.
func TestObserveNeverCallsTheExecutor(t *testing.T) {
	// 1. the decision: observe never confirms, even with --yes
	f := &fake{}
	dec := Decide(config.ModeObserve, true)
	res := Run(context.Background(), mixedActions(), GuardExec{Inner: f, Observe: !dec.Confirm}, dec.Confirm, &bytes.Buffer{}, time.Now)
	if len(f.calls) != 0 {
		t.Fatalf("observe called the executor: %v", f.calls)
	}
	for _, r := range res {
		if r.Outcome != "dry-run" {
			t.Errorf("observe outcome %q for %s, want dry-run (\"would evict\")", r.Outcome, r.Action)
		}
	}
	// 2. the guard alone: even if a bug passes confirm=true, the executor is not reached
	f = &fake{}
	res = Run(context.Background(), mixedActions(), GuardExec{Inner: f, Observe: true}, true, &bytes.Buffer{}, time.Now)
	if len(f.calls) != 0 {
		t.Fatalf("the guard let calls through in observe mode: %v", f.calls)
	}
	for _, r := range res {
		if r.Outcome != "error" || !strings.Contains(r.Detail, ErrObserve.Error()) {
			t.Errorf("guarded %s: %q %q", r.Action, r.Outcome, r.Detail)
		}
	}
	// 3. auto with --yes does reach it (the guard is not simply blocking everything)
	f = &fake{}
	dec = Decide(config.ModeAuto, true)
	Run(context.Background(), mixedActions(), GuardExec{Inner: f, Observe: !dec.Confirm}, dec.Confirm, &bytes.Buffer{}, time.Now)
	if len(f.calls) != 5 {
		t.Fatalf("auto --yes made %d calls: %v", len(f.calls), f.calls)
	}
}

func TestPausedNeverGetsToPlanning(t *testing.T) {
	if d := Decide(config.ModePaused, true); !d.Paused || d.Confirm {
		t.Fatalf("%+v", d)
	}
	// and a guard with no inner executor refuses everything rather than panicking
	g := GuardExec{}
	for _, err := range []error{
		g.RemoveImage(context.Background(), "x"), g.RemoveVolume(context.Background(), "x"), g.PruneBuildCache(context.Background(), 1),
		g.RemoveDir(context.Background(), "/x"), g.EvictDir(context.Background(), "/x", "files", time.Now()),
	} {
		if !errors.Is(err, ErrObserve) {
			t.Errorf("%v", err)
		}
	}
}

const mountinfoSandboxed = `22 1 8:1 / / ro,relatime shared:1 - ext4 /dev/sda1 rw
40 22 8:1 /var/lib/silo /var/lib/silo rw,relatime shared:1 - ext4 /dev/sda1 rw
41 22 8:1 /var/lib/ci-cache /var/lib/ci-cache rw,relatime shared:1 - ext4 /dev/sda1 rw
42 22 8:1 /home/gitlab-runner/builds /home/gitlab-runner/builds rw,relatime shared:1 - ext4 /dev/sda1 rw
43 22 8:2 / /mnt/ro ro,relatime shared:3 - ext4 /dev/sdb1 ro
44 22 8:3 / /mnt/space\040dir rw,relatime shared:4 - ext4 /dev/sdc1 rw
`

func TestReadOnlyRoots(t *testing.T) {
	exists := func(p string) bool { return p != "/var/lib/gone" }
	roots := []string{"/var/lib/ci-cache", "/var/lib/team-b-ci", "/home/gitlab-runner/builds", "/home/gitlab-runner/.cache", "/mnt/ro/x", "/mnt/space dir/c", "/var/lib/gone"}
	got := ReadOnlyRoots(strings.NewReader(mountinfoSandboxed), roots, exists)
	want := "/home/gitlab-runner/.cache /mnt/ro/x /var/lib/team-b-ci"
	if strings.Join(got, " ") != want {
		t.Errorf("read-only roots:\n got %s\nwant %s", strings.Join(got, " "), want)
	}
	// rw everywhere: nothing to report
	if got := ReadOnlyRoots(strings.NewReader("22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n"), roots, exists); len(got) != 0 {
		t.Errorf("%v", got)
	}
	// the longest mount point decides, not the first listed
	rw := "22 1 8:1 / / ro shared:1 - ext4 /dev/sda1 rw\n23 22 8:1 /a /a rw shared:1 - ext4 /dev/sda1 rw\n24 23 8:1 /a/b /a/b ro shared:1 - ext4 /dev/sda1 rw\n"
	if got := ReadOnlyRoots(strings.NewReader(rw), []string{"/a/c", "/a/b/c", "/z"}, func(string) bool { return true }); strings.Join(got, " ") != "/a/b/c /z" {
		t.Errorf("%v", got)
	}
}

func TestMarkSandboxSkipsActionsUnderBadRoots(t *testing.T) {
	acts := mixedActions()
	acts[2].Item.Path = "/var/lib/team-b-ci/target"
	acts[3].Item.Path = "/var/lib/ci-cache/go"
	out := MarkSandbox(acts, []string{"/var/lib/team-b-ci"})
	if want := SandboxProblem("/var/lib/team-b-ci"); out[2].Skip != want || !strings.Contains(want, "not in the sandbox: re-run install.sh") {
		t.Fatalf("skip %q", out[2].Skip)
	}
	if out[3].Skip != "" || out[0].Skip != "" {
		t.Errorf("an action outside the bad root was skipped: %+v", out)
	}
	if acts[2].Skip != "" {
		t.Error("input mutated")
	}
	// a path that only shares a name prefix with the root is not under it
	acts[3].Item.Path = "/var/lib/team-b-ci-other/x"
	if out := MarkSandbox(acts, []string{"/var/lib/team-b-ci"}); out[3].Skip != "" {
		t.Errorf("/var/lib/team-b-ci-other is not under /var/lib/team-b-ci: %q", out[3].Skip)
	}
	// and with Run, a skipped action never reaches the executor
	f := &fake{}
	Run(context.Background(), MarkSandbox(acts, []string{"/var/lib/team-b-ci"}), f, true, &bytes.Buffer{}, time.Now)
	for _, c := range f.calls {
		if strings.Contains(c, "team-b-ci/") {
			t.Errorf("acted under a root that is not in the sandbox: %v", f.calls)
		}
	}
}
