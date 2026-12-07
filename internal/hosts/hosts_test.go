package hosts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "hosts.json"))
}

func TestEnrollStoresOnlyTheHash(t *testing.T) {
	s := newStore(t)
	tok, err := s.Enroll("ci-2", false, t0)
	if err != nil || tok == "" {
		t.Fatal(tok, err)
	}
	raw, _ := os.ReadFile(s.Path)
	if strings.Contains(string(raw), tok) {
		t.Fatal("hosts.json holds the token itself")
	}
	if !strings.Contains(string(raw), HashToken(tok)) {
		t.Fatal("hosts.json does not hold the token's sha256")
	}
	h, ok := s.ByToken(tok)
	if !ok || h.Name != "ci-2" || !h.JoinedAt.Equal(t0) || h.Revoked {
		t.Fatalf("ByToken: %+v %v", h, ok)
	}
	if _, ok := s.ByToken(tok + "x"); ok {
		t.Fatal("a wrong token matched")
	}
	if _, ok := s.ByToken(""); ok {
		t.Fatal("an empty token matched")
	}
	if fi, _ := os.Stat(s.Path); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want 0640", fi.Mode().Perm())
	}
}

func TestRejoinNeedsForceAndRotates(t *testing.T) {
	s := newStore(t)
	old, _ := s.Enroll("h", false, t0)
	if _, err := s.Enroll("h", false, t0); !errors.Is(err, ErrExists) {
		t.Fatalf("re-join without force: %v", err)
	}
	if _, ok := s.ByToken(old); !ok {
		t.Fatal("a refused re-join must not touch the old token")
	}
	fresh, err := s.Enroll("h", true, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ByToken(old); ok {
		t.Fatal("the old token still works after a forced re-join")
	}
	h, ok := s.ByToken(fresh)
	if !ok || h.Revoked || !h.JoinedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("forced re-join: %+v", h)
	}
}

func TestRevokeAndUnknown(t *testing.T) {
	s := newStore(t)
	tok, _ := s.Enroll("h", false, t0)
	if err := s.Revoke("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
	if err := s.Revoke("h"); err != nil {
		t.Fatal(err)
	}
	h, ok := s.ByToken(tok)
	if !ok || !h.Revoked {
		t.Fatalf("revoked host: %+v %v", h, ok)
	}
}

// The running server and the CLI are two Stores on one file: a change made by
// one must be seen by the other without a restart.
func TestOtherProcessChangesAreSeen(t *testing.T) {
	a := newStore(t)
	b := NewStore(a.Path)
	tok, _ := a.Enroll("h", false, t0)
	if h, _ := b.ByToken(tok); h.Revoked {
		t.Fatal("not revoked yet")
	}
	if err := b.Revoke("h"); err != nil {
		t.Fatal(err)
	}
	if h, ok := a.ByToken(tok); !ok || !h.Revoked {
		t.Fatalf("the first store missed the revoke: %+v %v", h, ok)
	}
	if hs, _ := a.List(); len(hs) != 1 {
		t.Fatalf("hosts %v", hs)
	}
}

func TestTouchNeverUndoesARevoke(t *testing.T) {
	srv := newStore(t)
	cli := NewStore(srv.Path)
	tok, _ := srv.Enroll("h", false, t0)
	srv.Touch("h", t0) // the server caches the file here
	if err := cli.Revoke("h"); err != nil {
		t.Fatal(err)
	}
	srv.Touch("h", t0.Add(2*time.Minute)) // a push arrives after the revoke
	h, _ := srv.ByToken(tok)
	if !h.Revoked {
		t.Fatal("a last_seen write overwrote the revoke")
	}
	if !h.LastSeen.Equal(t0.Add(2 * time.Minute)) {
		t.Errorf("last_seen %v", h.LastSeen)
	}
}

func TestTouchWritesAtMostOncePerMinute(t *testing.T) {
	s := newStore(t)
	s.Enroll("h", false, t0)
	s.Touch("h", t0)
	fi1, _ := os.Stat(s.Path)
	s.Touch("h", t0.Add(30*time.Second))
	fi2, _ := os.Stat(s.Path)
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Error("a touch inside the minute rewrote the file")
	}
	s.Touch("h", t0.Add(61*time.Second))
	h, _ := s.Get("h")
	if !h.LastSeen.Equal(t0.Add(61 * time.Second)) {
		t.Errorf("last_seen %v", h.LastSeen)
	}
	s.Touch("ghost", t0) // unknown host: no panic, no entry
	if hs, _ := s.List(); len(hs) != 1 {
		t.Fatalf("hosts %v", hs)
	}
}

func TestMissingAndBrokenFile(t *testing.T) {
	s := newStore(t)
	if hs, err := s.List(); err != nil || len(hs) != 0 {
		t.Fatalf("missing file: %v %v", hs, err)
	}
	os.WriteFile(s.Path, []byte("{torn"), 0o640)
	if _, err := s.List(); err == nil {
		t.Fatal("a torn hosts.json must be an error, not an empty list")
	}
	if _, ok := s.ByToken("x"); ok {
		t.Fatal("matched against a torn file")
	}
}

// The fleet-wide enroll token must not undo an operator's revoke; deleting the host clears it.
func TestRevokedHostCannotRejoinUntilDeleted(t *testing.T) {
	s := newStore(t)
	old, _ := s.Enroll("h", false, t0)
	if err := s.Revoke("h"); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		if _, err := s.Enroll("h", force, t0.Add(time.Hour)); !errors.Is(err, ErrRevoked) {
			t.Fatalf("force=%v: re-join of a revoked host: %v, want ErrRevoked", force, err)
		}
	}
	if h, ok := s.ByToken(old); !ok || !h.Revoked {
		t.Fatalf("the revoked host must stay revoked: %+v %v", h, ok)
	}
	if err := s.Delete("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete unknown: %v", err)
	}
	if err := s.Delete("h"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ByToken(old); ok {
		t.Fatal("the old token works after delete")
	}
	if _, err := s.Enroll("h", false, t0.Add(2*time.Hour)); err != nil {
		t.Fatalf("join after delete: %v", err)
	}
}
