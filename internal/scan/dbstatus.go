package scan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// DBStatusFile is written by `silo db serve` in the state dir and read by the scan, like last-apply.json.
const DBStatusFile = "db-status.json"

// DBStaleAfter is how old a status may be before the page says the daemon is silent (it rewrites the file at
// least once a minute).
const DBStaleAfter = 5 * time.Minute

// DBStatus is the warm database engine of one host: what is cached, who holds a lease, how often a lease
// was a copy of a template (hit) rather than a build.
type DBStatus struct {
	Time         time.Time    `json:"time"`
	Engine       string       `json:"engine"`  // image reference
	Running      bool         `json:"running"` // the engine container answered
	Note         string       `json:"note,omitempty"`
	TmpfsCap     int64        `json:"tmpfs_cap"`
	Used         int64        `json:"used"` // bytes of every silo database
	MaxTemplates int          `json:"max_templates"`
	MaxLeases    int          `json:"max_leases"`
	Templates    []DBTemplate `json:"templates"`
	Leases       []DBLease    `json:"leases"`
	Hits         int          `json:"hits"`   // leases of the last 7 days that copied a template
	Builds       int          `json:"builds"` // templates built in the last 7 days
	Projects     []DBProject  `json:"projects,omitempty"`
}

// DBTemplate is one migrated database kept warm (an item of kind db-template).
type DBTemplate struct {
	Name      string    `json:"name"`
	Key       string    `json:"key"` // first 12 hex chars of the template key
	Project   string    `json:"project"`
	Size      int64     `json:"size"`
	BuiltAt   time.Time `json:"built_at"`
	BuildMS   int64     `json:"build_ms"`
	LastLease time.Time `json:"last_lease"`
	Leases    int       `json:"leases"` // leases ever taken from it
}

// DBLease is a live throwaway database.
type DBLease struct {
	Name    string    `json:"name"`
	Key     string    `json:"key"`
	Project string    `json:"project"`
	Holder  string    `json:"holder,omitempty"` // CI job id
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	Size    int64     `json:"size"`
}

// DBProject is the lease record of one project over the last 7 days.
type DBProject struct {
	Project    string  `json:"project"`
	Hits       int     `json:"hits"`
	Builds     int     `json:"builds"`
	HitAvgMS   float64 `json:"hit_avg_ms"`
	BuildAvgMS float64 `json:"build_avg_ms"`
}

// ReadDBStatus returns nil when the host runs no database engine or the file cannot be read.
func ReadDBStatus(dir string) *DBStatus {
	b, err := os.ReadFile(filepath.Join(dir, DBStatusFile))
	if err != nil {
		return nil
	}
	var s DBStatus
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

// WriteDBStatus replaces dir/db-status.json atomically.
func WriteDBStatus(dir string, s *DBStatus) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".db-status-*.tmp")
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
	return os.Rename(tmp.Name(), filepath.Join(dir, DBStatusFile))
}
