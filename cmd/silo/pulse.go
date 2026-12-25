package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

// cmdPulse records the running CI jobs, the load of the last minute and the state of the warm databases, and sends
// them to the pool server.
func cmdPulse(args []string) error {
	var c common
	fs := flag.NewFlagSet("pulse", flag.ExitOnError)
	c.flags(fs)
	asJSON := fs.Bool("json", false, "print what was recorded as JSON")
	pushURL := fs.String("push", "", "send it to this pool server URL (the same as --server here: a pulse needs no config)")
	freePct := fs.Float64("emergency-free-pct", 0, "a disk with less than this percentage free is an emergency (0 = off)")
	emergencyCmd := fs.String("emergency-cmd", "", "shell command to start in an emergency, at most every 3 minutes (needs --emergency-free-pct)")
	var ag agentFlags
	ag.flags(fs)
	fs.Parse(args)
	if !(*freePct >= 0 && *freePct < 100) { // NaN too
		return fmt.Errorf("--emergency-free-pct must be at least 0 and below 100")
	}
	if *emergencyCmd != "" && *freePct == 0 {
		return fmt.Errorf("--emergency-cmd needs --emergency-free-pct")
	}
	url := ag.server
	if url == "" {
		url = *pushURL
	}
	if url != "" && ag.tokenFile == "" {
		return fmt.Errorf("--server needs --token-file")
	}
	_, store, err := c.load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second) // the next one starts after a minute
	defer cancel()
	now := time.Now()
	em := pulse.Emergency{FreePct: *freePct, Cmd: *emergencyCmd, Log: jobLogger(journalWarn(os.Stderr), "pulse"),
		Disks: func() ([]scan.Disk, error) { return disksNow(store) }}
	low, wait := em.Check(ctx, store.Dir, now)
	defer wait() // after the push, and before cancel
	m, err := pulse.Take(ctx, store.Dir, "/", nil, low, now)
	if err != nil {
		return err
	}
	if m.Host, err = os.Hostname(); err != nil {
		return err
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(m); err != nil {
			return err
		}
	}
	if url == "" {
		return nil
	}
	tok, err := push.ReadToken(ag.tokenFile)
	if err != nil {
		return fmt.Errorf("push: %w (the pulse is recorded here)", err)
	}
	err = (&push.Client{URL: url, Token: tok}).SendPulse(ctx, m)
	var no *push.Refused
	if errors.As(err, &no) && (no.Code == http.StatusNotFound || no.Code == http.StatusMethodNotAllowed) {
		return nil // a server from before the pulse: its pages still have the scans
	}
	if err != nil {
		return fmt.Errorf("push: %w (the pulse is recorded here, the next one carries it again)", err)
	}
	return nil
}

// disksNow measures the disks of the newest scan again, which costs a statfs each. The scan has left out the pseudo
// file systems and the network mounts.
func disksNow(store state.Store) ([]scan.Disk, error) {
	snap, err := store.ReadNewest()
	if err != nil {
		return nil, err
	}
	ask := make([]scan.Disk, len(snap.Disks))
	for i, d := range snap.Disks {
		ask[i] = scan.Disk{Mount: d.Mount, FS: d.FS} // no numbers: one that cannot be read must not keep those of the scan
	}
	disks, warns := scan.RefreshDisks(ask)
	if len(warns) > 0 {
		err = errors.New(strings.Join(warns, "; "))
	}
	return disks, err
}

// journalWarn marks each line as a warning when f is the journal: silo-pulse.service has LogLevelMax=notice, which
// drops unmarked lines. The journal removes the mark, so the line stays JSON.
func journalWarn(f *os.File) io.Writer {
	var st syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &st) == nil && os.Getenv("JOURNAL_STREAM") == fmt.Sprintf("%d:%d", st.Dev, st.Ino) {
		return markWarn{f}
	}
	return f
}

type markWarn struct{ w io.Writer }

func (m markWarn) Write(p []byte) (int, error) {
	if _, err := m.w.Write(append([]byte("<4>"), p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}
