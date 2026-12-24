package scan

import (
	"time"

	"github.com/your-moon/silo/internal/jobs"
)

const (
	KindDir        = "dir"
	KindImage      = "image"
	KindVolume     = "volume"
	KindBuildCache = "buildcache"
	// KindDBTemplate is a migrated database template of `silo db`. It lives in RAM (the engine's tmpfs), so it
	// is never an item of a disk: silo db ranks and evicts it with plan.Rank, the same rule as the disk items.
	KindDBTemplate = "db-template"
)

const OwnerUnknown = "unknown"

type Disk struct {
	Mount string `json:"mount"`
	FS    string `json:"fs"`
	Size  int64  `json:"size"`
	Used  int64  `json:"used"`
	Free  int64  `json:"free"`
	Burst int64  `json:"burst,omitempty"` // largest rise of used bytes between two scans <= 30 min apart in 7 d, as of this scan
	// NoAtime is true when the mount is mounted noatime: reading a file never moves its atime, so a cache that is
	// only read looks as old as its last write.
	NoAtime bool `json:"noatime,omitempty"`
}

func (d Disk) UsedPct() float64 {
	if d.Used+d.Free == 0 {
		return 0
	}
	return 100 * float64(d.Used) / float64(d.Used+d.Free)
}

// Item is one thing that can be cleared. Size is what clearing it frees
// (unique size for images), in bytes.
type Item struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Kind        string       `json:"kind"`
	Sub         string       `json:"sub,omitempty"` // proxy | build-cache | job-cache for dirs
	Owner       string       `json:"owner"`
	Size        int64        `json:"size"`
	LastUsed    time.Time    `json:"last_used"`
	Files       int64        `json:"files,omitempty"`
	Mount       string       `json:"mount"`
	InUse       bool         `json:"in_use,omitempty"`
	Dangling    bool         `json:"dangling,omitempty"`
	Shared      bool         `json:"shared,omitempty"`
	UsageCount  int          `json:"usage_count,omitempty"`
	Path        string       `json:"path,omitempty"`
	Ref         string       `json:"ref,omitempty"` // what docker commands take (repo:tag, image id, volume name, builder)
	Builder     string       `json:"builder,omitempty"`
	Partial     bool         `json:"partial,omitempty"`       // some files unreadable
	Stopped     bool         `json:"stopped,omitempty"`       // in use, but only by stopped containers
	LastUsedSrc string       `json:"last_used_src,omitempty"` // mtime | buildkit | running | container | history | first-seen
	Approx      bool         `json:"approx,omitempty"`        // size came from the docker CLI, rounded to 3 digits
	ImageID     string       `json:"image_id,omitempty"`
	ParentID    string       `json:"parent_id,omitempty"`
	Tags        []string     `json:"tags,omitempty"`
	Labels      string       `json:"labels,omitempty"`
	MeasuredAt  time.Time    `json:"measured_at,omitempty"`  // when Size was actually measured (directories)
	Reused      bool         `json:"reused,omitempty"`       // Size is carried over from an earlier scan, not measured now
	Unmeasured  bool         `json:"unmeasured,omitempty"`   // never walked yet (disk busy); Size is unknown, not 0
	StaleReason string       `json:"stale_reason,omitempty"` // why a due walk was skipped, e.g. "io pressure 81%"
	Evict       string       `json:"evict,omitempty"`        // children | files: apply may delete idle parts of this directory instead of all of it
	Idle        []IdleBucket `json:"idle,omitempty"`         // with Evict: bytes idle for >= each cutoff (cumulative)
	Service     string       `json:"service,omitempty"`      // name of the shared cache service this is: measure only, in no owner budget
	Identity    string       `json:"identity,omitempty"`     // fleet-wide name of a directory cache (config identity, else its name): the same cache on several hosts
	Remote      string       `json:"remote,omitempty"`       // file system type when the directory lives on a shared or network mount (virtiofs): another host's disk, not counted here
	Checkouts   []Checkout   `json:"checkouts,omitempty"`    // evict checkouts: each git checkout under this directory, relative path
	// NoAtime marks a directory that is emptied whole and sits on a noatime mount: its last use is the newest
	// mtime only, which says when it was written, not when it was read. The rank puts it after every item whose
	// last use is known.
	NoAtime bool `json:"noatime,omitempty"`
}

// MeasuredTime is when the item's size was measured; snapTime for snapshots
// written before measured_at existed.
func (it Item) MeasuredTime(snapTime time.Time) time.Time {
	if !it.MeasuredAt.IsZero() {
		return it.MeasuredAt
	}
	return snapTime
}

// Checkout is one git checkout inside a runner builds directory: Path is relative to that directory
// (<slot>/<group>/<project>), Size its allocated bytes, LastUsed the newest use inside it.
type Checkout struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	LastUsed time.Time `json:"last_used,omitempty"`
}

const SchemaVersion = 1

// Agent is what the host says about itself and its configuration, so the pool
// page can show drift between hosts.
type Agent struct {
	Version         string   `json:"version,omitempty"`          // silo build (git describe)
	ConfigSHA       string   `json:"config_sha256,omitempty"`    // of the effective config text
	ConfigSource    string   `json:"config_source,omitempty"`    // server | last-good | local
	Mode            string   `json:"mode,omitempty"`             // auto | observe | paused
	ConfigNote      string   `json:"config_note,omitempty"`      // why the source is not the server
	ConfigError     string   `json:"config_error,omitempty"`     // the server's config was refused, last good kept
	SandboxProblems []string `json:"sandbox_problems,omitempty"` // clean roots the apply unit cannot write
	ConfigIgnored   []string `json:"config_ignored,omitempty"`   // server config keys that would widen what apply may delete: ignored, the local file is the allow-list
}

type Snapshot struct {
	SchemaVersion int            `json:"schema_version"`
	Partial       bool           `json:"partial,omitempty"` // a collector failed or could not read everything
	Time          time.Time      `json:"time"`
	Host          string         `json:"host"`
	Disks         []Disk         `json:"disks"`
	Items         []Item         `json:"items"`
	Warns         []string       `json:"warnings,omitempty"`
	LastApply     *LastApply     `json:"last_apply,omitempty"` // the host's most recent cleanup, read from the state dir
	LastCheck     *LastCheck     `json:"last_check,omitempty"` // the host's most recent apply run, even one that deleted nothing
	Evictions     []Eviction     `json:"evictions,omitempty"`  // what apply freed in the last 7 days
	Agent         *Agent         `json:"agent,omitempty"`
	Hardware      *Hardware      `json:"hardware,omitempty"`      // libvirt guest disks seen here, and this guest's own VM uuid
	IOFull        *float64       `json:"io_full_avg10,omitempty"` // /proc/pressure/io "full avg10" at the start of the scan (as of Time)
	Jobs          []jobs.Job     `json:"jobs,omitempty"`          // finished CI jobs the runner journal gained since the last scan (the server keeps its own record)
	Prewarm       []PrewarmEntry `json:"prewarm,omitempty"`       // base images apply pulled (or tried to) in the last 7 days
	DB            *DBStatus      `json:"db,omitempty"`            // this host's warm database engine (silo db serve), read from the state dir
	Runner        *RunnerConfig  `json:"runner,omitempty"`        // how many jobs the gitlab-runner here runs at once
	JobsNote      string         `json:"jobs_note,omitempty"`     // why the journal could not be read, e.g. not in group systemd-journal

	// Set by the pool server on receipt, never by the agent (the server overwrites anything sent).
	ReceivedAt time.Time `json:"received_at,omitempty"` // server clock when the snapshot arrived
	Replayed   bool      `json:"replayed,omitempty"`    // arrived late from an agent's push backlog
}

// SeenAt is when the snapshot reached the server, or its own scan time when
// no server recorded one (a local store, or a snapshot from before phase C).
// Staleness is measured from it, so a host with a wrong clock is not stale
// just because its timestamps are off.
func (s *Snapshot) SeenAt() time.Time {
	if !s.ReceivedAt.IsZero() {
		return s.ReceivedAt
	}
	return s.Time
}

// ClockSkew is how far the host's clock was from the server's when the
// snapshot arrived (positive: the host is ahead). Zero when unknown or when
// the snapshot came late from a backlog, which says nothing about the clock.
func (s *Snapshot) ClockSkew() time.Duration {
	if s.ReceivedAt.IsZero() || s.Replayed {
		return 0
	}
	return s.Time.Sub(s.ReceivedAt)
}

func (s *Snapshot) Disk(mount string) *Disk {
	for i := range s.Disks {
		if s.Disks[i].Mount == mount {
			return &s.Disks[i]
		}
	}
	return nil
}
