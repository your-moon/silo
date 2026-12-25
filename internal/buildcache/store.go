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

// Store is the blob store. Safe for concurrent use.
type Store struct {
	Dir      string
	MaxEntry int64
	Now      func() time.Time

	mu      sync.Mutex
	stats   map[string]*counters
	use     map[string]usage // by protocol, from the last walk
	usedA   time.Time
	walking bool
}

// usage is what a protocol takes on disk: bytes as stored, so after compression.
type usage struct{ entries, bytes int64 }

func NewStore(dir string, maxEntry int64) *Store {
	if maxEntry <= 0 {
		maxEntry = DefaultMaxEntry
	}
	return &Store{Dir: dir, MaxEntry: maxEntry, Now: time.Now, stats: map[string]*counters{}}
}

func (s *Store) counter(proto string) *counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.stats[proto]
	if c == nil {
		c = &counters{}
		s.stats[proto] = c
	}
	return c
}

// Miss counts a lookup that never reached the store (the reader could not be identified).
func (s *Store) Miss(proto string) { s.counter(proto).misses.Add(1) }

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
	c := s.counter(proto)
	b, p, err := s.find(nss, proto, key)
	if err != nil {
		c.misses.Add(1)
		return nil, err
	}
	now := s.Now()
	_ = os.Chtimes(p, now, now) // best effort: a read-only store still serves
	c.hits.Add(1)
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
	c := s.counter(proto)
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
	s.recordPutUsage(proto, fi.Size(), hadOld, oldSize)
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

func (s *Store) recordPutUsage(proto string, newSize int64, hadOld bool, oldSize int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.use == nil {
		return
	}
	u := s.use[proto]
	if hadOld {
		u.bytes += newSize - oldSize
	} else {
		u.entries++
		u.bytes += newSize
	}
	if u.bytes < 0 {
		u.bytes = 0
	}
	s.use[proto] = u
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

// usageEvery is how often Stats reconciles on-disk totals against external evictions (silo apply).
// New Puts update usage in O(1), so a full tree walk only needs to run occasionally in the background.
const usageEvery = 10 * time.Minute

// Stats lists every protocol seen since start or found on disk. The first call walks the store synchronously
// so an initial page load shows real totals; Put updates totals incrementally and later full walks run in the
// background at most every 10 minutes so dashboard requests never stall on a large cache tree.
func (s *Store) Stats() []ProtoStats {
	s.mu.Lock()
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
	names := map[string]bool{}
	for k := range s.stats {
		names[k] = true
	}
	for k := range s.use {
		names[k] = true
	}
	var out []ProtoStats
	for k := range names {
		ps := ProtoStats{Proto: k, Entries: s.use[k].entries, Bytes: s.use[k].bytes}
		if c := s.stats[k]; c != nil {
			ps.Hits, ps.Misses, ps.Puts, ps.Rejected = c.hits.Load(), c.misses.Load(), c.puts.Load(), c.rejected.Load()
		}
		out = append(out, ps)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Proto < out[j].Proto })
	return out
}

// walk counts entries and bytes per protocol: <dir>/<ns>/<proto>/<xx>/<key>.
func (s *Store) walk() map[string]usage {
	out := map[string]usage{}
	nss, _ := os.ReadDir(s.Dir)
	for _, ns := range nss {
		protos, _ := os.ReadDir(filepath.Join(s.Dir, ns.Name()))
		for _, pr := range protos {
			u := out[pr.Name()]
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
			out[pr.Name()] = u
		}
	}
	return out
}
