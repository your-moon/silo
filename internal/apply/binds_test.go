package apply

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/plan"
	"github.com/your-moon/silo/internal/scan"
)

// dockerSocket serves the three Engine API calls a scan makes, with one container list.
func dockerSocket(t *testing.T, root, containers string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short: a unix socket path is limited to ~100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/info", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"DockerRootDir":%q}`, root) })
	mux.HandleFunc("/v1.44/system/df", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"Images":[],"Volumes":[],"BuildCache":[]}`)
	})
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, containers) })
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

// A directory a running container has bind-mounted is in use whatever its mtime says: the scan marks it, the
// plan will not pick it, and apply's re-check skips it even when the plan was made before the container started.
func TestScanMarksBindMountedDirInUseAndApplySkipsIt(t *testing.T) {
	old := time.Now().Add(-20 * 24 * time.Hour)
	caches := filepath.Join(t.TempDir(), "caches")
	for _, name := range []string{"mounted", "mounted-below", "stopped", "idle"} {
		p := filepath.Join(caches, name, "sub", "f")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 5000), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{p, filepath.Dir(p), filepath.Join(caches, name)} {
			os.Chtimes(q, old, old)
		}
	}
	containers := fmt.Sprintf(`[
	  {"Id":"a","State":"running","Mounts":[{"Type":"bind","Source":%q}]},
	  {"Id":"b","State":"running","Mounts":[{"Type":"bind","Source":%q}]},
	  {"Id":"c","State":"exited","Mounts":[{"Type":"bind","Source":%q}]}]`,
		filepath.Join(caches, "mounted"), filepath.Join(caches, "mounted-below", "sub"), filepath.Join(caches, "stopped"))
	cfg, err := config.Parse([]byte(fmt.Sprintf("caches:\n  - {name: c, path: %q, kind: job-cache, clean: true, owner: o}\n", caches+"/*")), true)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := scan.Run(context.Background(), scan.Options{Config: cfg, Socket: dockerSocket(t, t.TempDir(), containers),
		Pressure: func() (float64, bool) { return 0, false }, OwnPSI: func() (float64, bool) { return 0, false }})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]scan.Item{}
	for _, it := range snap.Items {
		if it.Kind == scan.KindDir {
			byName[filepath.Base(it.Path)] = it
		}
	}
	for name, want := range map[string]bool{"mounted": true, "mounted-below": true, "stopped": false, "idle": false} {
		it, ok := byName[name]
		if !ok {
			t.Fatalf("%s not scanned: %v %v", name, snap.Warns, byName)
		}
		if it.InUse != want {
			t.Errorf("%s: in use = %v, want %v", name, it.InUse, want)
		}
	}
	// apply: the plan was made before the container started (planned.InUse false); the fresh scan says in use.
	o := plan.Options{Now: snap.Time, ProtectRecent: 2 * time.Hour, IncludeUnknown: true}
	allowed := AllowedPath(cfg.CleanPaths())
	for name, wantSkip := range map[string]bool{"mounted": true, "mounted-below": true, "stopped": false, "idle": false} {
		planned := byName[name]
		planned.InUse = false
		fresh := byName[name]
		got := Recheck(planned, &fresh, o, allowed)
		if wantSkip && got != "in use by a running container" {
			t.Errorf("%s: re-check says %q, want it skipped as in use", name, got)
		}
		if !wantSkip && got != "" {
			t.Errorf("%s: re-check skips with %q", name, got)
		}
	}
}
