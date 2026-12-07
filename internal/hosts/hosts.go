// Package hosts is the server's register of joined hosts: DATA/hosts.json
// holds each host's name, the sha256 of its token (never the token), when it
// joined, when it was last seen, and whether it is revoked. The server and
// `silo hosts` both use it; the running server notices a change to the file
// by itself.
package hosts

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

var (
	ErrExists   = errors.New("host already joined")
	ErrNotFound = errors.New("no such host")
	// ErrRevoked: a revoked host cannot join again with the enroll token, not even with force; the operator
	// must run `silo hosts delete NAME` on the server first.
	ErrRevoked = errors.New("host is revoked")
)

type Host struct {
	Name        string    `json:"name"`
	TokenSHA256 string    `json:"token_sha256"`
	JoinedAt    time.Time `json:"joined_at"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
	Revoked     bool      `json:"revoked,omitempty"`
}

type fileFmt struct {
	Hosts []Host `json:"hosts"`
}

// Store reads and writes one hosts.json.
type Store struct {
	Path string

	mu     sync.Mutex
	cached []Host
	key    fileKey
	loaded bool
	seen   map[string]time.Time // last_seen writes, at most one a minute per host
}

type fileKey struct {
	mod  time.Time
	size int64
	ino  uint64
}

func NewStore(path string) *Store { return &Store{Path: path, seen: map[string]time.Time{}} }

// HashToken is the stored form of a token.
func HashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// NewToken is 32 random bytes, URL-safe.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func keyOf(fi os.FileInfo) fileKey {
	k := fileKey{mod: fi.ModTime(), size: fi.Size()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		k.ino = uint64(st.Ino)
	}
	return k
}

func readFile(path string) ([]Host, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f fileFmt
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return f.Hosts, nil
}

// List returns every host, sorted by name, re-reading the file only when it changed.
func (s *Store) List() ([]Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *Store) listLocked() ([]Host, error) {
	fi, err := os.Stat(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		s.cached, s.loaded, s.key = nil, true, fileKey{}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if k := keyOf(fi); !s.loaded || k != s.key {
		hs, err := readFile(s.Path)
		if err != nil {
			return nil, err
		}
		sort.Slice(hs, func(i, j int) bool { return hs[i].Name < hs[j].Name })
		s.cached, s.key, s.loaded = hs, k, true
	}
	out := make([]Host, len(s.cached))
	copy(out, s.cached)
	return out, nil
}

// Get returns the named host.
func (s *Store) Get(name string) (Host, bool) {
	hs, _ := s.List()
	for _, h := range hs {
		if h.Name == name {
			return h, true
		}
	}
	return Host{}, false
}

// ByToken finds the host that owns tok (revoked hosts included: the caller
// must look at Revoked).
func (s *Store) ByToken(tok string) (Host, bool) {
	if tok == "" {
		return Host{}, false
	}
	want := HashToken(tok)
	hs, _ := s.List()
	for _, h := range hs {
		if subtle.ConstantTimeCompare([]byte(h.TokenSHA256), []byte(want)) == 1 {
			return h, true
		}
	}
	return Host{}, false
}

// update runs fn on a fresh read of the file under an exclusive lock on the
// directory (shared with other processes) and writes the result atomically.
func (s *Store) update(fn func(hs []Host) ([]Host, error)) error {
	dir := filepath.Dir(s.Path)
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(d.Fd()), syscall.LOCK_UN)
	hs, err := readFile(s.Path)
	if err != nil {
		return err
	}
	hs, err = fn(hs)
	if err != nil {
		return err
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].Name < hs[j].Name })
	b, err := json.MarshalIndent(fileFmt{Hosts: hs}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hosts-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Run as root (sudo silo hosts revoke), the file would become unreadable for the
	// server's user: hand it to whoever owns the directory.
	if os.Geteuid() == 0 {
		if fi, err := os.Stat(dir); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				_ = os.Chown(tmp.Name(), int(st.Uid), int(st.Gid))
			}
		}
	}
	return os.Rename(tmp.Name(), s.Path)
}

// Enroll registers name and returns its new token. A name that already exists
// is refused unless force, which rotates its token and resets joined_at. A revoked host is refused even with
// force (ErrRevoked): the enroll token is shared by the whole fleet, so it must not undo an operator's revoke.
func (s *Store) Enroll(name string, force bool, now time.Time) (string, error) {
	tok, err := NewToken()
	if err != nil {
		return "", err
	}
	err = s.update(func(hs []Host) ([]Host, error) {
		for i := range hs {
			if hs[i].Name != name {
				continue
			}
			if hs[i].Revoked {
				return nil, ErrRevoked
			}
			if !force {
				return nil, ErrExists
			}
			hs[i] = Host{Name: name, TokenSHA256: HashToken(tok), JoinedAt: now.UTC()}
			return hs, nil
		}
		return append(hs, Host{Name: name, TokenSHA256: HashToken(tok), JoinedAt: now.UTC()}), nil
	})
	if err != nil {
		return "", err
	}
	return tok, nil
}

// Revoke stops the host's token from working. The host and its data stay listed.
func (s *Store) Revoke(name string) error {
	return s.update(func(hs []Host) ([]Host, error) {
		for i := range hs {
			if hs[i].Name == name {
				hs[i].Revoked = true
				return hs, nil
			}
		}
		return nil, ErrNotFound
	})
}

// Delete removes the host from the list: its token stops working and the name is free to join again. This is
// how an operator clears a revoked host. The host's data stays on disk.
func (s *Store) Delete(name string) error {
	return s.update(func(hs []Host) ([]Host, error) {
		for i := range hs {
			if hs[i].Name == name {
				return append(hs[:i:i], hs[i+1:]...), nil
			}
		}
		return nil, ErrNotFound
	})
}

// Touch records last_seen, at most once a minute per host. It re-reads the
// file before writing, so a revoke made meanwhile is never overwritten.
func (s *Store) Touch(name string, now time.Time) {
	s.mu.Lock()
	if t, ok := s.seen[name]; ok && now.Sub(t) < time.Minute {
		s.mu.Unlock()
		return
	}
	s.seen[name] = now
	s.mu.Unlock()
	_ = s.update(func(hs []Host) ([]Host, error) {
		for i := range hs {
			if hs[i].Name == name {
				hs[i].LastSeen = now.UTC()
				return hs, nil
			}
		}
		return nil, ErrNotFound
	})
}
