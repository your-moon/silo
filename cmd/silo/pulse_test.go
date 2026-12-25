package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

// A disk that is low is pushed even though its emergency command fails.
func TestPulseIsPushedWhenTheEmergencyCommandFails(t *testing.T) {
	var got []pulse.Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m pulse.Message
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		got = append(got, m)
	}))
	defer srv.Close()
	dir, mount := t.TempDir(), t.TempDir()
	token, runs := filepath.Join(dir, "token"), filepath.Join(dir, "runs")
	if err := os.WriteFile(token, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The scan saw plenty of space; what counts is now, and a machine that runs tests is never 99.999 % free.
	disks := []scan.Disk{{Mount: mount, Size: 100, Free: 100}, {Mount: filepath.Join(mount, "gone"), Size: 100, Used: 100}}
	if err := (state.Store{Dir: dir}).Save(&scan.Snapshot{Host: "ci-1", Time: time.Now().UTC(), Disks: disks}); err != nil {
		t.Fatal(err)
	}
	args := []string{"--state-dir", dir, "--server", srv.URL, "--token-file", token,
		"--emergency-free-pct", "99.999", "--emergency-cmd", "echo run >> '" + runs + "'; exit 1"}
	for range 2 {
		if err := cmdPulse(args); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 {
		t.Fatalf("%d pulses pushed, want 2", len(got))
	}
	for _, m := range got {
		if len(m.Live.LowDisk) != 1 || m.Live.LowDisk[0] != mount {
			t.Errorf("low disks %v, want only %s", m.Live.LowDisk, mount)
		}
	}
	if b, _ := os.ReadFile(runs); string(b) != "run\n" {
		t.Errorf("the command must start once in two pulses, got %q", b)
	}
}

func TestPulseRefusesBadEmergencyFlags(t *testing.T) {
	for _, args := range [][]string{{"--emergency-free-pct", "-1"}, {"--emergency-free-pct", "100"}, {"--emergency-free-pct", "nan"}, {"--emergency-cmd", "true"}} {
		if err := cmdPulse(append(args, "--state-dir", t.TempDir())); err == nil || !strings.Contains(err.Error(), "--emergency-free-pct") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestJournalLinesAreMarkedAsWarnings(t *testing.T) {
	var b bytes.Buffer
	jobLogger(markWarn{&b}, "pulse").Warn("emergency_low_disk")
	line, ok := strings.CutPrefix(b.String(), "<4>")
	if !ok || !json.Valid([]byte(line)) {
		t.Fatalf("%q", b.String())
	}
	t.Setenv("JOURNAL_STREAM", "1:2") // some other stream's
	if w := journalWarn(os.Stderr); w != os.Stderr {
		t.Fatal("marked a stream that is not the journal")
	}
}
