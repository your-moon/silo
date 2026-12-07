package state

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/scan"
)

// HistoryWindow bounds how far back snapshots are read for growth and last-used.
const HistoryWindow = 10 * 24 * time.Hour

// DefaultDir is /var/lib/silo when writable, else the user's state dir.
func DefaultDir() string {
	if writable("/var/lib/silo") {
		return "/var/lib/silo"
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		h, _ := os.UserHomeDir()
		base = filepath.Join(h, ".local", "state")
	}
	return filepath.Join(base, "silo")
}

func writable(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".w")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

type Store struct{ Dir string }

const (
	stamp    = "20060102T150405Z"
	plainExt = ".json"
	gzExt    = ".json.gz"
)

// Retention tiers: every snapshot for RawWindow, then one per hour until
// HourlyWindow, then one per day until DefaultRetention. RawWindow is the
// burst window: a burst needs two scans at most 30 minutes apart, which only
// the raw tier still has.
const (
	RawWindow        = forecast.BurstWindow // 7 d
	HourlyWindow     = 14 * 24 * time.Hour
	DefaultRetention = 90 * 24 * time.Hour
)

func fileFor(t time.Time) string  { return "scan-" + t.UTC().Format(stamp) + gzExt }
func plainFor(t time.Time) string { return "scan-" + t.UTC().Format(stamp) + plainExt }

func timeOf(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, "scan-") {
		return time.Time{}, false
	}
	body := strings.TrimPrefix(name, "scan-")
	switch {
	case strings.HasSuffix(body, gzExt):
		body = strings.TrimSuffix(body, gzExt)
	case strings.HasSuffix(body, plainExt):
		body = strings.TrimSuffix(body, plainExt)
	default:
		return time.Time{}, false
	}
	t, err := time.Parse(stamp, body)
	return t, err == nil
}

// file is one snapshot file in the store.
type file struct {
	Name string
	T    time.Time
}

// files lists the snapshot files, oldest first. When a snapshot exists both
// plain and gzipped (a compaction cut short) the gzipped one is listed.
func (s Store) files() ([]file, error) {
	entries, err := os.ReadDir(s.Dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	byTime := map[int64]file{}
	for _, e := range entries {
		t, ok := timeOf(e.Name())
		if !ok {
			continue
		}
		k := t.UnixNano()
		if old, dup := byTime[k]; dup && strings.HasSuffix(old.Name, gzExt) {
			continue
		}
		byTime[k] = file{e.Name(), t}
	}
	out := make([]file, 0, len(byTime))
	for _, f := range byTime {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T.Before(out[j].T) })
	return out, nil
}

// Save writes one gzipped JSON file per scan: temp file, fsync, rename, so a
// reader never sees a half-written snapshot. Saving a scan time twice
// replaces the first copy, which is what makes re-sending a snapshot safe.
func (s Store) Save(snap *scan.Snapshot) error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	z, err := gz(b)
	if err != nil {
		return err
	}
	if err := writeAtomic(s.Dir, filepath.Join(s.Dir, fileFor(snap.Time)), z); err != nil {
		return err
	}
	os.Remove(filepath.Join(s.Dir, plainFor(snap.Time))) // an older plain copy of the same scan
	return nil
}

func gz(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func writeAtomic(dir, final string, b []byte) error {
	f, err := os.CreateTemp(dir, ".scan-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// Load returns snapshots taken at or after since (zero = all), oldest first.
// File names carry the scan time, so older files are never opened.
func (s Store) Load(since time.Time) ([]*scan.Snapshot, error) {
	fs, err := s.files()
	if err != nil {
		return nil, err
	}
	var out []*scan.Snapshot
	for _, f := range fs {
		if f.T.Before(since) {
			continue
		}
		snap, err := s.read(f.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	return out, nil
}

func (s Store) Latest() (*scan.Snapshot, []*scan.Snapshot, error) {
	newest := s.Newest()
	if newest.IsZero() {
		return nil, nil, fmt.Errorf("no snapshot in %s: run `silo scan` first", s.Dir)
	}
	all, err := s.Load(newest.Add(-HistoryWindow))
	if err != nil {
		return nil, nil, err
	}
	return all[len(all)-1], all[:len(all)-1], nil
}

// Change is how an item's size moved between two snapshots.
type Change struct {
	Known bool  // a baseline snapshot existed
	New   bool  // the item was absent in the baseline
	Delta int64 // bytes
}

type Growth struct {
	VsPrev Change
	Vs7d   Change
}

// MinWeekBaseline is how old a snapshot must be to count as the "7 days ago" baseline.
const MinWeekBaseline = 24 * time.Hour

// Baselines picks the previous snapshot and the one closest to 7 days before
// cur (older than MinWeekBaseline). Either may be nil.
func Baselines(cur *scan.Snapshot, history []*scan.Snapshot) (prev, week *scan.Snapshot) {
	if len(history) > 0 {
		prev = history[len(history)-1]
	}
	target := cur.Time.Add(-7 * 24 * time.Hour)
	var best time.Duration
	for _, h := range history {
		if cur.Time.Sub(h.Time) < MinWeekBaseline {
			continue
		}
		d := h.Time.Sub(target)
		if d < 0 {
			d = -d
		}
		if week == nil || d < best {
			week, best = h, d
		}
	}
	return
}

// SameMeasurement reports whether it and b carry the same measurement (a
// reused size is not a new data point, so it says nothing about growth).
func SameMeasurement(it, b scan.Item, baseTime time.Time) bool {
	return it.Reused && it.MeasuredAt.Equal(b.MeasuredTime(baseTime))
}

func change(it scan.Item, base *scan.Snapshot) Change {
	if base == nil {
		return Change{}
	}
	for _, b := range base.Items {
		if b.ID == it.ID {
			if SameMeasurement(it, b, base.Time) {
				return Change{}
			}
			return Change{Known: true, Delta: it.Size - b.Size}
		}
	}
	return Change{Known: true, New: true, Delta: it.Size}
}

func ItemGrowth(it scan.Item, prev, week *scan.Snapshot) Growth {
	return Growth{VsPrev: change(it, prev), Vs7d: change(it, week)}
}

func DiskDelta(d scan.Disk, base *scan.Snapshot) (int64, bool) {
	if base == nil {
		return 0, false
	}
	if b := base.Disk(d.Mount); b != nil {
		return d.Used - b.Used, true
	}
	return 0, false
}

// Newest returns the scan time of the newest snapshot file, or zero. It is
// the latest by scan time, so a snapshot that arrives late (a push backlog)
// never displaces it.
func (s Store) Newest() time.Time {
	fs, _ := s.files()
	if len(fs) == 0 {
		return time.Time{}
	}
	return fs[len(fs)-1].T
}

func (s Store) read(name string) (*scan.Snapshot, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, name))
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, gzExt) {
		if b, err = gunzip(b); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	var snap scan.Snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if snap.SchemaVersion > scan.SchemaVersion {
		return nil, fmt.Errorf("%s: schema_version %d is newer than this silo (%d)", name, snap.SchemaVersion, scan.SchemaVersion)
	}
	return &snap, nil
}

// Each streams snapshots taken at or after since, oldest first, one in
// memory at a time. A snapshot that cannot be read is skipped and its error
// returned in skipped; a long history must not die on one bad file.
func (s Store) Each(since time.Time, fn func(*scan.Snapshot)) (skipped []error) {
	fs, _ := s.files()
	for _, f := range fs {
		if f.T.Before(since) {
			continue
		}
		snap, err := s.read(f.Name)
		if err != nil {
			skipped = append(skipped, err)
			continue
		}
		fn(snap)
	}
	return skipped
}

// ReadNewest reads only the newest snapshot, without its history.
func (s Store) ReadNewest() (*scan.Snapshot, error) {
	fs, _ := s.files()
	if len(fs) == 0 {
		return nil, fmt.Errorf("no snapshot in %s: run `silo scan` first", s.Dir)
	}
	return s.read(fs[len(fs)-1].Name)
}

// Times lists the scan time of every snapshot, oldest first.
func (s Store) Times() []time.Time {
	fs, _ := s.files()
	out := make([]time.Time, len(fs))
	for i, f := range fs {
		out[i] = f.T
	}
	return out
}

// ReadAt reads the snapshot taken at exactly t.
func (s Store) ReadAt(t time.Time) (*scan.Snapshot, error) {
	fs, _ := s.files()
	for _, f := range fs {
		if f.T.Equal(t) {
			return s.read(f.Name)
		}
	}
	return nil, os.ErrNotExist
}

// Retain says which of times to keep (index-aligned). Every snapshot younger
// than RawWindow stays; older ones thin to the earliest of each hour until
// HourlyWindow and the earliest of each day until retention; older than
// retention go. The earliest of a bucket is chosen because a kept file then
// stays kept as time moves on: running it again changes nothing. The caller
// keeps the newest snapshot whatever this says.
func Retain(times []time.Time, now time.Time, retention time.Duration) []bool {
	keep := make([]bool, len(times))
	order := make([]int, len(times))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return times[order[a]].Before(times[order[b]]) })
	seen := map[string]bool{}
	for _, i := range order {
		age := now.Sub(times[i])
		var bucket string
		switch {
		case age > retention:
			continue
		case age <= RawWindow:
			keep[i] = true
			continue
		case age <= HourlyWindow:
			bucket = "h" + times[i].UTC().Truncate(time.Hour).Format(stamp)
		default:
			bucket = "d" + times[i].UTC().Truncate(24*time.Hour).Format(stamp)
		}
		if !seen[bucket] {
			seen[bucket] = true
			keep[i] = true
		}
	}
	return keep
}

// CompactResult is what one Compact pass did.
type CompactResult struct {
	Removed int     // snapshots thinned out or past retention
	Gzipped int     // plain .json files rewritten as .json.gz
	Failed  []error // files left as they were
}

// Compact thins the store by Retain (never removing the newest snapshot) and
// rewrites plain .json files as .json.gz. A plain file is deleted only after
// its gzipped copy was written, read back and found identical; on any error
// the original stays and the error is returned in Failed.
func (s Store) Compact(now time.Time, retention time.Duration) CompactResult {
	var res CompactResult
	fs, err := s.files()
	if err != nil {
		res.Failed = append(res.Failed, err)
		return res
	}
	times := make([]time.Time, len(fs))
	for i, f := range fs {
		times[i] = f.T
	}
	keep := Retain(times, now, retention)
	if len(fs) > 0 {
		keep[len(fs)-1] = true
	}
	for i, f := range fs {
		if keep[i] {
			continue
		}
		ok := true
		for _, n := range []string{fileFor(f.T), plainFor(f.T)} {
			if err := os.Remove(filepath.Join(s.Dir, n)); err != nil && !os.IsNotExist(err) {
				res.Failed = append(res.Failed, err)
				ok = false
			}
		}
		if ok {
			res.Removed++
		}
	}
	for i, f := range fs {
		if !keep[i] {
			continue
		}
		plain := filepath.Join(s.Dir, plainFor(f.T))
		if _, err := os.Stat(plain); err != nil {
			continue
		}
		if err := s.gzipFile(plain, filepath.Join(s.Dir, fileFor(f.T))); err != nil {
			res.Failed = append(res.Failed, err)
			continue
		}
		res.Gzipped++
	}
	return res
}

// gzipFile writes plain's bytes, gzipped, to final and removes plain once
// final reads back byte for byte. The file is never parsed, so a damaged
// snapshot is carried over as it is.
func (s Store) gzipFile(plain, final string) error {
	b, err := os.ReadFile(plain)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(final); err == nil {
		if back, err := gunzip(old); err == nil && bytes.Equal(back, b) {
			return os.Remove(plain) // a cut-short earlier run already did it
		}
	}
	z, err := gz(b)
	if err != nil {
		return err
	}
	if err := writeAtomic(s.Dir, final, z); err != nil {
		return err
	}
	back, err := os.ReadFile(final)
	if err != nil {
		return err
	}
	if got, err := gunzip(back); err != nil || !bytes.Equal(got, b) {
		os.Remove(final)
		return fmt.Errorf("%s: gzipped copy did not read back identical; original kept", filepath.Base(plain))
	}
	return os.Remove(plain)
}

const pushedFile = "pushed-through"

// Pushed is the scan time of the newest snapshot this agent has pushed to the
// server, or zero when it never recorded one.
func (s Store) Pushed() time.Time {
	b, err := os.ReadFile(filepath.Join(s.Dir, pushedFile))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}
	}
	return t
}

// SetPushed records that every snapshot up to and including t reached the server.
func (s Store) SetPushed(t time.Time) error {
	return writeAtomic(s.Dir, filepath.Join(s.Dir, pushedFile), []byte(t.UTC().Format(time.RFC3339Nano)+"\n"))
}
