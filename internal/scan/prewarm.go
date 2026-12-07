package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// PrewarmFile holds what the apply cycle pulled (or failed to pull) in the last 7 days, so the pool page can
// show it like the evictions.
const PrewarmFile = "prewarm.json"

// Prewarm outcomes.
const (
	PrewarmPulled    = "pulled"
	PrewarmFailed    = "failed"
	PrewarmWouldPull = "would pull" // observe mode
)

// PrewarmEntry is one attempt to pull a base image.
type PrewarmEntry struct {
	Time    time.Time `json:"time"`
	Image   string    `json:"image"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"` // the error of a failed pull
	Seconds float64   `json:"seconds,omitempty"`
}

// ReadPrewarm returns the entries of the last EvictionWindow before now.
func ReadPrewarm(dir string, now time.Time) []PrewarmEntry {
	b, err := os.ReadFile(filepath.Join(dir, PrewarmFile))
	if err != nil {
		return nil
	}
	var all, keep []PrewarmEntry
	if json.Unmarshal(b, &all) != nil {
		return nil
	}
	for _, e := range all {
		if now.Sub(e.Time) < EvictionWindow {
			keep = append(keep, e)
		}
	}
	return keep
}

// AppendPrewarm adds an entry and drops those older than the window, atomically.
func AppendPrewarm(dir string, now time.Time, e PrewarmEntry) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	all := append(ReadPrewarm(dir, now), e)
	if len(all) > 500 {
		all = all[len(all)-500:]
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".prewarm-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, PrewarmFile))
}
