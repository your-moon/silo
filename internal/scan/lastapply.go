package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// LastApplyFile is written by `silo apply --yes` in the state dir and
// attached to the next snapshot, so it reaches the pool server.
const LastApplyFile = "last-apply.json"

// MaxLastApplyActions caps the action lines kept in LastApply.
const MaxLastApplyActions = 50

// LastApply is the team-visible result of the most recent cleanup that did or
// tried something.
type LastApply struct {
	Time       time.Time `json:"time"`
	Done       int       `json:"done"`
	Skipped    int       `json:"skipped"`
	Failed     int       `json:"failed"`
	FreedBytes int64     `json:"freed_bytes"`
	Actions    []string  `json:"actions"` // up to 50 lines: errors first, then what was done
}

// WriteLastApply replaces dir/last-apply.json atomically.
func WriteLastApply(dir string, la LastApply) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(la)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".last-apply-*.tmp")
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
	return os.Rename(tmp.Name(), filepath.Join(dir, LastApplyFile))
}

// ReadLastApply returns nil when there is none or it cannot be read.
func ReadLastApply(dir string) *LastApply {
	b, err := os.ReadFile(filepath.Join(dir, LastApplyFile))
	if err != nil {
		return nil
	}
	var la LastApply
	if json.Unmarshal(b, &la) != nil || la.Time.IsZero() {
		return nil
	}
	return &la
}

// EvictionsFile holds what apply freed in the last 7 days, one entry per
// executed action; scan attaches it to each snapshot so the pool page can show it.
const EvictionsFile = "evictions.json"

// EvictionWindow is how long an eviction stays on the record.
const EvictionWindow = 7 * 24 * time.Hour

// Eviction is one executed cleanup action: Hours is the idle cutoff of an
// evict action, 0 when the whole item went.
type Eviction struct {
	Time  time.Time `json:"time"`
	Mount string    `json:"mount"`
	Hours int       `json:"hours"`
	Bytes int64     `json:"bytes"`
	// What was touched, so the pool page can say which project's cache a cold build lost.
	Name      string `json:"name,omitempty"`       // item name: go-build/build, runner-builds/r-ci-1, a volume name
	Path      string `json:"path,omitempty"`       // directory path, for a directory
	Owner     string `json:"owner,omitempty"`      // ci-shared, team-b, acme/lint-bot ...
	ProjectID string `json:"project_id,omitempty"` // GitLab project id when the item names one (runner cache volumes)
	Shared    bool   `json:"shared,omitempty"`     // a cache many projects use (Go build cache, node cache): not one project's
}

// ReadEvictions returns the entries of the last EvictionWindow before now.
func ReadEvictions(dir string, now time.Time) []Eviction {
	b, err := os.ReadFile(filepath.Join(dir, EvictionsFile))
	if err != nil {
		return nil
	}
	var all, keep []Eviction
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

// AppendEvictions adds new entries to dir/evictions.json and drops those
// older than the window, atomically.
func AppendEvictions(dir string, now time.Time, add []Eviction) error {
	if len(add) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(append(ReadEvictions(dir, now), add...))
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".evictions-*.tmp")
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
	return os.Rename(tmp.Name(), filepath.Join(dir, EvictionsFile))
}

// EvictedByMount sums evictions per mount and idle bucket (Hours; 0 = whole).
func EvictedByMount(ev []Eviction, mount string) (total int64, byHours map[int]int64) {
	byHours = map[int]int64{}
	for _, e := range ev {
		if e.Mount == mount {
			total += e.Bytes
			byHours[e.Hours] += e.Bytes
		}
	}
	return
}
