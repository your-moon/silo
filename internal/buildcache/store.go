// Package buildcache is a content-addressed blob store for remote build caches, with no protocol in it. A
// protocol adapter (Gradle, Go, Turborepo, sccache, Bazel) maps its routes onto OpenBlob, Stat and Put.
//
// Layout: <dir>/<namespace>/<protocol>/<key[:2]>/<key>. The namespace is the identity GitLab vouched for
// (p<project id>), so one project never reads another's entries. Writes go to a temporary file in the target
// directory and are renamed into place, so a reader sees a whole entry or none. A hit touches the entry's
// mtime: the store lives on a noatime mount and eviction (evict: files) goes by use. An entry that shrinks is
// stored gzip-compressed in the same one file (see compress.go).
package buildcache

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxEntry is the size cap of one entry when the config does not set one.
const DefaultMaxEntry = 100 << 20

var (
	ErrNotFound = errors.New("no such entry")
	ErrTooLarge = errors.New("entry over the size cap")
	ErrBadName  = errors.New("bad namespace, protocol or key")

	reKey   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{1,127}$`)
	reName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	tmpName = ".tmp-"
)

// ValidKey reports whether key is a name the store accepts (at least 2 characters, no path parts).
func ValidKey(key string) bool { return reKey.MatchString(key) }

type counters struct{ hits, misses, puts, rejected atomic.Int64 }

// nsProto is what counters and disk usage are kept by. The namespace is empty for a lookup by a caller that
// could not be identified.
type nsProto struct{ ns, proto string }

// Store is the blob store. Safe for concurrent use.
type Store struct {
	Dir      string
	MaxEntry int64
	Now      func() time.Time

	mu      sync.Mutex
	stats   map[nsProto]*counters
	use     map[nsProto]usage // from the last walk, kept up to date by Put
	usedA   time.Time
	walking bool
}

// usage is what a protocol of a namespace takes on disk: bytes as stored, so after compression.
type usage struct{ entries, bytes int64 }

func NewStore(dir string, maxEntry int64) *Store {
	if maxEntry <= 0 {
		maxEntry = DefaultMaxEntry
	}
	return &Store{Dir: dir, MaxEntry: maxEntry, Now: time.Now, stats: map[nsProto]*counters{}}
}

func (s *Store) counter(ns, proto string) *counters {
	if !reName.MatchString(ns) {
		ns = ""
	}
	k := nsProto{ns, proto}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.stats[k]
	if c == nil {
		c = &counters{}
		s.stats[k] = c
	}
	return c
}

// lookup counts one lookup by the caller that reads nss. It goes to the caller's own namespace, the first one,
// also when a fallback namespace had the entry: a branch's hit rate is what its jobs saw.
func (s *Store) lookup(nss []string, proto string, hit bool) {
	ns := ""
	if len(nss) > 0 {
		ns = nss[0]
	}
	if c := s.counter(ns, proto); hit {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
}

// Miss counts a lookup that never reached the store (the reader could not be identified).
func (s *Store) Miss(proto string) { s.lookup(nil, proto, false) }

func (s *Store) path(ns, proto, key string) (string, error) {
	if !reName.MatchString(ns) || !reName.MatchString(proto) || !ValidKey(key) {
		return "", ErrBadName
	}
	return filepath.Join(s.Dir, ns, proto, key[:2], key), nil
}

// Open returns the uncompressed entry and its size and counts a hit; ErrNotFound counts a miss. A hit touches
// the mtime.
func (s *Store) Open(ns, proto, key string) (io.ReadCloser, int64, error) {
	return s.OpenFirst([]string{ns}, proto, key)
}

// OpenFirst is OpenBlob for a caller that only wants the uncompressed bytes.
func (s *Store) OpenFirst(nss []string, proto, key string) (io.ReadCloser, int64, error) {
	b, err := s.OpenBlob(nss, proto, key)
	if err != nil {
		return nil, 0, err
	}
	r, err := b.Reader()
	if err != nil {
		b.Close()
		return nil, 0, ErrNotFound
	}
	return r, b.Size, nil
}

// OpenBlob checks each namespace in order, returning the first hit (and touching its mtime) and counting
// exactly one hit or one miss for proto regardless of how many namespaces were tried.
func (s *Store) OpenBlob(nss []string, proto, key string) (*Blob, error) {
	b, err := s.openTouch(nss, proto, key)
	s.lookup(nss, proto, err == nil)
	return b, err
}

// openTouch is OpenBlob without counting, for a caller whose one lookup takes more than one entry.
func (s *Store) openTouch(nss []string, proto, key string) (*Blob, error) {
	b, p, err := s.find(nss, proto, key)
	if err != nil {
		return nil, err
	}
	now := s.Now()
	_ = os.Chtimes(p, now, now) // best effort: a read-only store still serves
	return b, nil
}

// find opens the entry in the first namespace that has a readable one, without counting or touching.
func (s *Store) find(nss []string, proto, key string) (*Blob, string, error) {
	if len(nss) == 0 {
		return nil, "", ErrBadName
	}
	var lastErr error = ErrNotFound
	for _, ns := range nss {
		p, err := s.path(ns, proto, key)
		if err != nil {
			lastErr = err
			continue
		}
		b, err := openBlob(p)
		if err != nil {
			lastErr = ErrNotFound
			continue
		}
		return b, p, nil
	}
	return nil, "", lastErr
}

// Stat answers "is there an entry", and its uncompressed size, without counting or touching.
func (s *Store) Stat(ns, proto, key string) (int64, error) {
	return s.StatFirst([]string{ns}, proto, key)
}

// StatFirst is Stat across namespaces in order.
func (s *Store) StatFirst(nss []string, proto, key string) (int64, error) {
	b, _, err := s.find(nss, proto, key)
	if err != nil {
		return 0, err
	}
	defer b.Close()
	return b.Size, nil
}

// Put stores r as the entry, compressed when that makes it smaller. size is the declared length, or -1 when unknown; one over the cap is refused
// before a byte is read, and a body that turns out longer than the cap is cut off and refused. The cap is on the
// uncompressed size.
func (s *Store) Put(ns, proto, key string, r io.Reader, size int64) error {
	c := s.counter(ns, proto)
	p, err := s.path(ns, proto, key)
	if err != nil {
		return err
	}
	if size > s.MaxEntry {
		c.rejected.Add(1)
		return ErrTooLarge
	}
	src := io.LimitReader(r, s.MaxEntry+1)
	var head bytes.Buffer
	if _, err := io.CopyN(&head, src, sampleLen); err != nil && err != io.EOF {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpName+"*")
	if err != nil {
		return err
	}
	defer func() { // tmp may be swapped for a plain copy below
		tmp.Close()
		os.Remove(tmp.Name()) // a no-op after the rename
	}()
	n, unshrunk, err := writeEntry(tmp, head.Bytes(), src)
	switch {
	case err != nil:
		return err
	case n > s.MaxEntry:
		c.rejected.Add(1)
		return ErrTooLarge
	case size >= 0 && n != size:
		return io.ErrUnexpectedEOF
	}
	if unshrunk {
		plain, err := plainCopy(dir, tmp.Name())
		if err != nil {
			return err
		}
		tmp.Close()
		os.Remove(tmp.Name())
		tmp = plain
	}
	fi, err := tmp.Stat()
	if err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	var oldSize int64
	hadOld := false
	if oldFi, err := os.Stat(p); err == nil && oldFi.Mode().IsRegular() {
		oldSize = oldFi.Size()
		hadOld = true
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return err
	}
	c.puts.Add(1)
	s.recordPutUsage(nsProto{ns, proto}, fi.Size(), hadOld, oldSize)
	return nil
}

// plainCopy writes the uncompressed form of the entry at path to a new temporary file in dir.
func plainCopy(dir, path string) (*os.File, error) {
	b, err := openBlob(path)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	r, err := b.Reader()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, tmpName+"*")
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

func (s *Store) recordPutUsage(k nsProto, newSize int64, hadOld bool, oldSize int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.use == nil {
		return
	}
	u := s.use[k]
	if hadOld {
		u.bytes += newSize - oldSize
	} else {
		u.entries++
		u.bytes += newSize
	}
	if u.bytes < 0 {
		u.bytes = 0
	}
	s.use[k] = u
}

// ProtoStats is one protocol's row on the pool page: counters since the server started, and what is on disk.
type ProtoStats struct {
	Proto    string
	Hits     int64
	Misses   int64
	Puts     int64
	Rejected int64
	Entries  int64
	Bytes    int64
}

// HitRate is hits over lookups, 0 with none.
func (p ProtoStats) HitRate() float64 {
	if p.Hits+p.Misses == 0 {
		return 0
	}
	return float64(p.Hits) / float64(p.Hits+p.Misses)
}

// ProjectStats is one protocol of one namespace: p<project id>, or p<project id>_branch for the project's other
// branches and merge requests. Lookups count for the namespace of the job that asked, also when the entry came
// from the default branch's.
type ProjectStats struct {
	Namespace string
	Proto     string
	Hits      int64
	Misses    int64
	Puts      int64
	Rejected  int64
	Entries   int64
	Bytes     int64
}

// usageEvery is how often Stats reconciles on-disk totals against external evictions (silo apply).
// New Puts update usage in O(1), so a full tree walk only needs to run occasionally in the background.
const usageEvery = 10 * time.Minute

// Stats lists every protocol seen since start or found on disk. The first call walks the store synchronously
// so an initial page load shows real totals; Put updates totals incrementally and later full walks run in the
// background at most every 10 minutes so dashboard requests never stall on a large cache tree.
func (s *Store) Stats() []ProtoStats {
	byProto := map[string]ProtoStats{}
	for _, r := range s.rows() {
		ps := byProto[r.Proto]
		ps.Proto = r.Proto
		ps.Hits += r.Hits
		ps.Misses += r.Misses
		ps.Puts += r.Puts
		ps.Rejected += r.Rejected
		ps.Entries += r.Entries
		ps.Bytes += r.Bytes
		byProto[r.Proto] = ps
	}
	var out []ProtoStats
	for _, ps := range byProto {
		out = append(out, ps)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Proto < out[j].Proto })
	return out
}

// ProjectStats is Stats per namespace, sorted by namespace and protocol. Lookups by callers that could not be
// identified belong to no project: they are only in Stats.
func (s *Store) ProjectStats() []ProjectStats {
	var out []ProjectStats
	for _, r := range s.rows() {
		if r.Namespace != "" {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Proto < out[j].Proto
	})
	return out
}

// rows joins the counters and the usage on disk, walking the store when that is due.
func (s *Store) rows() []ProjectStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.use == nil {
		s.mu.Unlock()
		u := s.walk()
		s.mu.Lock()
		if s.use == nil {
			s.use, s.usedA = u, s.Now()
		}
	} else if !s.walking && s.Now().Sub(s.usedA) >= usageEvery {
		s.walking = true
		go func() {
			u := s.walk()
			s.mu.Lock()
			s.use, s.usedA, s.walking = u, s.Now(), false
			s.mu.Unlock()
		}()
	}
	keys := map[nsProto]bool{}
	for k := range s.stats {
		keys[k] = true
	}
	for k := range s.use {
		keys[k] = true
	}
	out := make([]ProjectStats, 0, len(keys))
	for k := range keys {
		r := ProjectStats{Namespace: k.ns, Proto: k.proto, Entries: s.use[k].entries, Bytes: s.use[k].bytes}
		if c := s.stats[k]; c != nil {
			r.Hits, r.Misses, r.Puts, r.Rejected = c.hits.Load(), c.misses.Load(), c.puts.Load(), c.rejected.Load()
		}
		out = append(out, r)
	}
	return out
}

// walk counts entries and bytes per namespace and protocol: <dir>/<ns>/<proto>/<xx>/<key>.
func (s *Store) walk() map[nsProto]usage {
	out := map[nsProto]usage{}
	nss, _ := os.ReadDir(s.Dir)
	for _, ns := range nss {
		protos, _ := os.ReadDir(filepath.Join(s.Dir, ns.Name()))
		for _, pr := range protos {
			var u usage
			filepath.WalkDir(filepath.Join(s.Dir, ns.Name(), pr.Name()), func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || len(d.Name()) >= len(tmpName) && d.Name()[:len(tmpName)] == tmpName {
					return nil
				}
				if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
					u.entries++
					u.bytes += fi.Size()
				}
				return nil
			})
			out[nsProto{ns.Name(), pr.Name()}] = u
		}
	}
	return out
}
