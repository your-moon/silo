package pulse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/scan"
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
	m, err := Take(context.Background(), dir, root, src, nil, now)
	if err != nil || m.Live.Last != nil || len(m.Live.Running) != 1 {
		t.Fatalf("one reading is no average: %+v %v", m, err)
	}
	stat(300, 100+100)
	m, err = Take(context.Background(), dir, root, src, nil, now.Add(time.Minute))
	if err != nil || m.Live.Last == nil || m.Live.Last.CPU != 75 || m.Live.Last.Jobs != 1 || len(m.Samples) != 1 {
		t.Fatalf("%+v %v", m, err)
	}
	l, at, ok := Read(dir)
	if !ok || at.IsZero() || l.Running[0].Project != "acme/api" || l.Last.CPU != 75 {
		t.Fatalf("%+v", l)
	}
	// A machine without /proc still says what runs.
	m, err = Take(context.Background(), dir, t.TempDir(), src, nil, now.Add(2*time.Minute))
	if err != nil || m.Live.LoadNote == "" || len(m.Live.Running) != 1 {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestAPulseCarriesTheDatabaseStatus(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	src := func(context.Context, []string) ([]byte, string, error) { return nil, "", nil }
	if m, err := Take(context.Background(), dir, t.TempDir(), src, nil, now); err != nil || m.Live.DB != nil {
		t.Fatalf("a host without the daemon: %+v %v", m.Live.DB, err)
	}
	if err := scan.WriteDBStatus(dir, &scan.DBStatus{Time: now, Running: true, Hits: 3}); err != nil {
		t.Fatal(err)
	}
	m, err := Take(context.Background(), dir, t.TempDir(), src, nil, now.Add(time.Minute))
	if err != nil || m.Live.DB == nil || m.Live.DB.Hits != 3 || !m.Live.DB.Time.Equal(now) {
		t.Fatalf("%+v %v", m.Live.DB, err)
	}
	if l, _, ok := Read(dir); !ok || l.DB == nil || l.DB.Hits != 3 {
		t.Fatalf("the live file: %+v", l.DB)
	}
}

var noon = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// guard is an Emergency below 5 % on disks with the given free percentages, and its log.
func guard(cmd string, free map[string]int64) (Emergency, *bytes.Buffer) {
	var log bytes.Buffer
	return Emergency{FreePct: 5, Cmd: cmd, Log: slog.New(slog.NewJSONHandler(&log, nil)), Disks: func() (out []scan.Disk, err error) {
		for _, m := range []string{"/", "/data", "/gone"} {
			if f, ok := free[m]; ok && f >= 0 {
				out = append(out, scan.Disk{Mount: m, Size: 110, Used: 100 - f, Free: f}) // 10 are root's, as on ext4
			} else if ok {
				out, err = append(out, scan.Disk{Mount: m}), errors.New("mount "+m+": input/output error")
			}
		}
		return out, err
	}}, &log
}

func ran(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func TestEmergencyNamesTheDisksBelowTheThreshold(t *testing.T) {
	for name, c := range map[string]struct {
		free map[string]int64
		want []string
	}{
		"plenty":            {map[string]int64{"/": 50, "/data": 6}, nil},
		"exactly at it":     {map[string]int64{"/": 5}, nil},
		"one below":         {map[string]int64{"/": 50, "/data": 4}, []string{"/data"}},
		"full":              {map[string]int64{"/": 0, "/data": 1}, []string{"/", "/data"}},
		"one is unreadable": {map[string]int64{"/": 50, "/data": 4, "/gone": -1}, []string{"/data"}},
	} {
		dir := t.TempDir()
		e, log := guard("", c.free)
		low, wait := e.Check(context.Background(), dir, noon)
		wait()
		if !reflect.DeepEqual(low, c.want) {
			t.Errorf("%s: low = %v, want %v", name, low, c.want)
		}
		if got := strings.Contains(log.String(), `"msg":"emergency_low_disk"`); got != (c.want != nil) {
			t.Errorf("%s: log %q", name, log)
		}
		if got := strings.Contains(log.String(), "emergency_disks_unread"); got != (name == "one is unreadable") {
			t.Errorf("%s: log %q", name, log)
		}
		if _, err := os.Stat(filepath.Join(dir, emergencyStamp)); err == nil {
			t.Errorf("%s: a stamp without a command", name)
		}
	}
	off := Emergency{Disks: func() ([]scan.Disk, error) { t.Fatal("off, but it looked at the disks"); return nil, nil }}
	if low, wait := off.Check(context.Background(), t.TempDir(), noon); low != nil || wait == nil {
		t.Fatal(low)
	}
}

func TestALowDiskIsInThePulse(t *testing.T) {
	dir := t.TempDir()
	src := func(context.Context, []string) ([]byte, string, error) { return nil, "", nil }
	m, err := Take(context.Background(), dir, t.TempDir(), src, []string{"/data"}, noon)
	if err != nil || !reflect.DeepEqual(m.Live.LowDisk, []string{"/data"}) {
		t.Fatalf("%v %v", m.Live.LowDisk, err)
	}
	if l, _, ok := Read(dir); !ok || !reflect.DeepEqual(l.LowDisk, []string{"/data"}) {
		t.Fatalf("the live file: %v", l.LowDisk)
	}
}

func TestEmergencyCommandStartsOncePerCooldown(t *testing.T) {
	dir, out := t.TempDir(), filepath.Join(t.TempDir(), "runs")
	free := map[string]int64{"/": 50}
	e, _ := guard("printf x >> '"+out+"'", free)
	at := func(d time.Duration, want int) {
		t.Helper()
		_, wait := e.Check(context.Background(), dir, noon.Add(d))
		wait()
		if n := ran(t, out); n != want {
			t.Fatalf("after %v: %d runs, want %d", d, n, want)
		}
	}
	at(0, 0) // enough free
	free["/"] = 2
	at(time.Minute, 1)
	at(2*time.Minute, 1)
	at(3*time.Minute, 1)
	at(4*time.Minute, 2)
	at(5*time.Minute, 2)
	at(-time.Hour, 3) // the clock was set back: the stamp from the future does not hold it up
	at(-time.Hour+time.Minute, 3)
	if fi, err := os.Stat(filepath.Join(dir, emergencyStamp)); err != nil || fi.Size() != 0 {
		t.Fatalf("the stamp must need no space: %v %v", fi, err)
	}
}

func TestEmergencyCommandDoesNotStartWithoutAStamp(t *testing.T) {
	out := filepath.Join(t.TempDir(), "runs")
	notADir := filepath.Join(t.TempDir(), "file")
	os.WriteFile(notADir, nil, 0o644)
	e, log := guard("printf x >> '"+out+"'", map[string]int64{"/": 2})
	low, wait := e.Check(context.Background(), notADir, noon)
	wait()
	if len(low) != 1 || ran(t, out) != 0 || !strings.Contains(log.String(), "emergency_stamp_failed") {
		t.Fatalf("%v, %d runs, log %s", low, ran(t, out), log)
	}
}

func TestAFailedEmergencyCommandIsLoggedAndCoolsDown(t *testing.T) {
	dir := t.TempDir()
	e, log := guard("echo access denied >&2; : s3cret; exit 3", map[string]int64{"/": 2})
	for i := range 2 {
		low, wait := e.Check(context.Background(), dir, noon.Add(time.Duration(i)*time.Minute))
		wait()
		if len(low) != 1 {
			t.Fatal(low)
		}
	}
	got := log.String()
	if strings.Count(got, "emergency_command_failed") != 1 || !strings.Contains(got, `"error":"exit status 3"`) || !strings.Contains(got, `"output":"access denied"`) {
		t.Fatal(got)
	}
	if strings.Contains(got, "s3cret") {
		t.Fatalf("the command is in the log: %s", got)
	}
}

// A command that hangs holds up neither the pulse nor, past its deadline, the end of it.
func TestAHangingEmergencyCommandEndsWithThePulse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e, log := guard("sleep 60 & sleep 60", map[string]int64{"/": 2})
	start := time.Now()
	_, wait := e.Check(ctx, t.TempDir(), noon)
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Check waited %v for the command", d)
	}
	cancel()
	wait()
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("it ran on for %v", d)
	}
	if !strings.Contains(log.String(), "emergency_command_failed") {
		t.Fatal(log)
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	var b tail
	for range 100 {
		fmt.Fprint(&b, strings.Repeat("a", 100))
	}
	fmt.Fprint(&b, "end")
	if len(b) != 1024 || !strings.HasSuffix(string(b), "aend") {
		t.Fatalf("%d bytes", len(b))
	}
}
