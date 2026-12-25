package memo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Retention is how long a record is kept (and trusted: an older one answers "miss").
	Retention = 14 * 24 * time.Hour
	// MaxPerProject is the most records one project keeps (Store.Max); the oldest go first.
	MaxPerProject = 50000
	// MaxArtifactBytesPerProject caps total stored artifact bytes per project namespace (Store.MaxArtifactBytes).
	MaxArtifactBytesPerProject int64 = 4 << 30
	// pruneEvery is how often a write pays for listing a project's directory.
	pruneEvery = 10 * time.Minute
	// orphanAfter is how long an artifact without a record stays: a client uploads first and records after that.
	orphanAfter = time.Hour

	artifactDir = "artifacts"
	artifactExt = ".tar.gz"
)

var reKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidKey reports whether k is a key this package made (it is also a file name, so nothing else passes).
func ValidKey(k string) bool { return reKey.MatchString(k) }

// Record is one passed step. It holds no secret: never the token, never an env value.
type Record struct {
	Name      string    `json:"name"`
	Project   string    `json:"project"` // the verified identity (GitLab project id), what isolates projects
	Label     string    `json:"label"`   // the project's path, for people
	Host      string    `json:"host"`
	JobID     int64     `json:"job_id"`
	DurationS float64   `json:"duration_s"`
	Time      time.Time `json:"time"` // the server's clock when the record arrived

	// Set for a step with outputs (--out): the archive in artifacts/<key>.tar.gz next to the record.
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	ArtifactSize   int64  `json:"artifact_size,omitempty"`
}

// Stats is what the page shows for one project.
type Stats struct {
	Project string    `json:"project"`
	Label   string    `json:"label"`
	Hits    int       `json:"hits"`
	Misses  int       `json:"misses"`
	SavedS  float64   `json:"saved_s"` // the recorded durations of the skipped runs
	LastHit time.Time `json:"last_hit"`
}

// Store keeps DATA/memo/<project-hash>/<key>.json, DATA/memo/<project-hash>/artifacts/<key>.tar.gz and
// DATA/memo/<project-hash>/stats.json.
// The project is whatever the caller verified; a key can only be read from the directory of the
// project that asks, so one project never sees another's records.
type Store struct {
	Dir string
	Now func() time.Time
	Max int // records kept per project
	// MaxArtifact is the size cap of one artifact.
	MaxArtifact int64
	// MaxArtifactBytes caps total artifact bytes kept per project namespace (oldest evicted first; <= 0 disables).
	MaxArtifactBytes int64

	mu       sync.Mutex
	lastPrun map[string]time.Time
	stats    map[string]*Stats
}

func NewStore(dir string) *Store {
	return &Store{Dir: dir, Now: time.Now, Max: MaxPerProject, MaxArtifact: MaxArtifact, MaxArtifactBytes: MaxArtifactBytesPerProject, lastPrun: map[string]time.Time{}, stats: map[string]*Stats{}}
}

// ProjectDir is where a project's records live: its identity hashed, so a path never reaches the file system.
func (s *Store) ProjectDir(project string) string {
	sum := sha256.Sum256([]byte(project))
	return filepath.Join(s.Dir, hex.EncodeToString(sum[:8]))
}

// Get returns the record for key, or false: no record, one older than Retention, one that does not
// belong to project, or one that cannot be read. It counts a hit or a miss for the page.
func (s *Store) Get(project, key string) (Record, bool) {
	if !ValidKey(key) {
		return Record{}, false
	}
	rec, ok := s.read(project, key)
	s.Count(project, rec, ok)
	return rec, ok
}

// Peek is Get without counting: it reads, touches no stats and makes no directory. A lookup whose caller
// is not verified yet uses it, and Count it once the caller is.
func (s *Store) Peek(project, key string) (Record, bool) {
	if !ValidKey(key) {
		return Record{}, false
	}
	return s.read(project, key)
}

// Count adds one lookup to the page numbers of project.
func (s *Store) Count(project string, rec Record, hit bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.statsLocked(project)
	if hit {
		st.Hits++
		st.SavedS += rec.DurationS
		st.LastHit = s.Now().UTC()
	} else {
		st.Misses++
	}
	s.saveStatsLocked(project, st)
}

func (s *Store) read(project, key string) (Record, bool) {
	b, err := os.ReadFile(filepath.Join(s.ProjectDir(project), key+".json"))
	if err != nil {
		return Record{}, false
	}
	var rec Record
	if json.Unmarshal(b, &rec) != nil || rec.Project != project {
		return Record{}, false
	}
	if s.Now().Sub(rec.Time) > Retention {
		return Record{}, false
	}
	return rec, true
}

// Put stores a record for the verified project (rec.Project is set to it, rec.Time to now; rec.Label is the
// project's path as far as it is known) and prunes the
// project's directory when it is due.
func (s *Store) Put(project, key string, rec Record) error {
	if err := s.putRecord(project, key, rec); err != nil {
		return err
	}
	s.SetLabel(project, rec.Label)
	return nil
}

// putRecord is Put without the page's label. A branch namespace is written with it: it must not show up on the
// page as a second project with the same name.
func (s *Store) putRecord(project, key string, rec Record) error {
	if !ValidKey(key) {
		return os.ErrInvalid
	}
	rec.Project = project
	rec.Time = s.Now().UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	dir := s.ProjectDir(project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, key+".json"), b, rec.Time); err != nil {
		return err
	}
	s.mu.Lock()
	due := s.Now().Sub(s.lastPrun[project]) >= pruneEvery
	if due {
		s.lastPrun[project] = s.Now()
	}
	s.mu.Unlock()
	if due {
		s.prune(dir)
	}
	return nil
}

func (s *Store) artifactPath(project, key string) string {
	return filepath.Join(s.ProjectDir(project), artifactDir, key+artifactExt)
}

// PutArtifact stores r as the outputs of key. size is the declared length, or -1 when unknown, and sha what the
// content must hash to. A reader sees the old archive or the whole new one.
func (s *Store) PutArtifact(project, key string, r io.Reader, size int64, sha string) error {
	if !ValidKey(key) {
		return os.ErrInvalid
	}
	if size > s.MaxArtifact {
		return tooLarge(s.MaxArtifact)
	}
	p := s.artifactPath(project, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), &capReader{r: r, limit: s.MaxArtifact})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return fmt.Errorf("%w: got %s", errArtifactSHA, got)
	}
	now := s.Now()
	_ = os.Chtimes(tmp.Name(), now, now)
	return os.Rename(tmp.Name(), p)
}

var errArtifactSHA = errors.New("the artifact does not have the sha256 it was sent with")

// OpenArtifact returns the stored outputs of key and their size.
func (s *Store) OpenArtifact(project, key string) (*os.File, int64, error) {
	if !ValidKey(key) {
		return nil, 0, os.ErrInvalid
	}
	f, err := os.Open(s.artifactPath(project, key))
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	now := s.Now()
	_ = os.Chtimes(s.artifactPath(project, key), now, now)
	return f, fi.Size(), nil
}

// SetLabel remembers the project's path for the page (empty is ignored).
func (s *Store) SetLabel(project, label string) {
	if label == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.statsLocked(project); st.Label != label {
		st.Label = label
		s.saveStatsLocked(project, st)
	}
}

// writeAtomic writes via a temp file and sets the modification time to the record's time: retention reads
// file times, never the files.
func writeAtomic(path string, b []byte, mtime time.Time) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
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
	_ = os.Chtimes(tmp.Name(), mtime, mtime)
	return os.Rename(tmp.Name(), path)
}

// prune drops records older than Retention, then the oldest beyond MaxPerProject, then the artifacts no record
// is left for.
func (s *Store) prune(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type rec struct {
		name string
		t    time.Time
	}
	var keep []rec
	now := s.Now()
	for _, e := range entries {
		n := e.Name()
		if len(n) != 64+5 || !ValidKey(n[:64]) {
			if len(n) > 5 && n[:5] == ".tmp-" {
				if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > time.Hour {
					os.Remove(filepath.Join(dir, n))
				}
			}
			continue // stats.json and anything else is not a record
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(fi.ModTime()) > Retention {
			os.Remove(filepath.Join(dir, n))
			continue
		}
		keep = append(keep, rec{n, fi.ModTime()})
	}
	if len(keep) > s.Max {
		sort.Slice(keep, func(i, j int) bool { return keep[i].t.Before(keep[j].t) })
		drop := len(keep) - s.Max
		for _, r := range keep[:drop] {
			os.Remove(filepath.Join(dir, r.name))
		}
		keep = keep[drop:]
	}
	arts, err := os.ReadDir(filepath.Join(dir, artifactDir))
	if err != nil {
		return
	}
	recorded := make(map[string]bool, len(keep))
	for _, r := range keep {
		recorded[r.name[:64]] = true
	}
	type art struct {
		name string
		key  string
		size int64
		t    time.Time
	}
	var keptArts []art
	var totalBytes int64
	for _, e := range arts { // also the .tmp- files of uploads that never ended
		fi, err := e.Info()
		if err != nil {
			continue
		}
		key := strings.TrimSuffix(e.Name(), artifactExt)
		if !recorded[key] {
			if now.Sub(fi.ModTime()) > orphanAfter {
				os.Remove(filepath.Join(dir, artifactDir, e.Name()))
			}
			continue
		}
		if strings.HasSuffix(e.Name(), artifactExt) && ValidKey(key) {
			keptArts = append(keptArts, art{name: e.Name(), key: key, size: fi.Size(), t: fi.ModTime()})
			totalBytes += fi.Size()
		}
	}
	if s.MaxArtifactBytes > 0 && totalBytes > s.MaxArtifactBytes {
		sort.Slice(keptArts, func(i, j int) bool { return keptArts[i].t.Before(keptArts[j].t) })
		for _, a := range keptArts {
			if totalBytes <= s.MaxArtifactBytes {
				break
			}
			os.Remove(filepath.Join(dir, artifactDir, a.name))
			os.Remove(filepath.Join(dir, a.key+".json"))
			totalBytes -= a.size
		}
	}
}

func (s *Store) statsLocked(project string) *Stats {
	if st := s.stats[project]; st != nil {
		return st
	}
	st := &Stats{Project: project}
	if b, err := os.ReadFile(filepath.Join(s.ProjectDir(project), "stats.json")); err == nil {
		var old Stats
		if json.Unmarshal(b, &old) == nil && old.Project == project {
			st = &old
		}
	}
	s.stats[project] = st
	return st
}

func (s *Store) saveStatsLocked(project string, st *Stats) {
	dir := s.ProjectDir(project)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	b, _ := json.Marshal(st)
	_ = writeAtomic(filepath.Join(dir, "stats.json"), b, s.Now())
}

// AllStats is every project's page numbers, the biggest saver first.
func (s *Store) AllStats() []Stats {
	entries, _ := os.ReadDir(s.Dir)
	var out []Stats
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Dir, e.Name(), "stats.json"))
		if err != nil {
			continue
		}
		var st Stats
		if json.Unmarshal(b, &st) != nil || st.Project == "" {
			continue
		}
		if live := s.stats[st.Project]; live != nil {
			st = *live
		}
		if st.Label == "" {
			st.Label = st.Project
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SavedS != out[j].SavedS {
			return out[i].SavedS > out[j].SavedS
		}
		return out[i].Label < out[j].Label
	})
	return out
}
