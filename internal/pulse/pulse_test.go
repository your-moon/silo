package pulse

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTwoPulsesMakeASample(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	stat := func(user, idle int) {
		os.MkdirAll(filepath.Join(root, "proc"), 0o755)
		os.WriteFile(filepath.Join(root, "proc/stat"), []byte(fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0\ncpu0 1 1 1 1 1 1 1 1 0 0\nbtime 100\n", user, idle)), 0o644)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	line := fmt.Sprintf(`{"MESSAGE":"Added job to processing list job=7 max_builds=2 pipeline_id=5 project_full_path=acme/api queue_size=1 time_in_queue_seconds=9","__REALTIME_TIMESTAMP":"%d","__CURSOR":"c1"}`, now.Add(-time.Minute).UnixMicro())
	n := 0
	src := func(ctx context.Context, args []string) ([]byte, string, error) {
		if n++; n == 1 {
			return []byte(line), "", nil
		}
		return nil, "", nil
	}
	stat(0, 0+100)
	m, err := Take(context.Background(), dir, root, src, now)
	if err != nil || m.Live.Last != nil || len(m.Live.Running) != 1 {
		t.Fatalf("one reading is no average: %+v %v", m, err)
	}
	stat(300, 100+100)
	m, err = Take(context.Background(), dir, root, src, now.Add(time.Minute))
	if err != nil || m.Live.Last == nil || m.Live.Last.CPU != 75 || m.Live.Last.Jobs != 1 || len(m.Samples) != 1 {
		t.Fatalf("%+v %v", m, err)
	}
	l, at, ok := Read(dir)
	if !ok || at.IsZero() || l.Running[0].Project != "acme/api" || l.Last.CPU != 75 {
		t.Fatalf("%+v", l)
	}
	// A machine without /proc still says what runs.
	m, err = Take(context.Background(), dir, t.TempDir(), src, now.Add(2*time.Minute))
	if err != nil || m.Live.LoadNote == "" || len(m.Live.Running) != 1 {
		t.Fatalf("%+v %v", m, err)
	}
}
