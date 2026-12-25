package memo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newStore(t *testing.T) (*Store, *time.Time) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s := NewStore(t.TempDir())
	s.Now = func() time.Time { return now }
	return s, &now
}

func key(i int) string {
	return Key(Inputs{Name: "n", Argv: []string{string(rune('a' + i%26)), string(rune('a' + i/26))}})
}

func count(t *testing.T, s *Store, project string) int {
	t.Helper()
	n := 0
	entries, _ := os.ReadDir(s.ProjectDir(project))
	for _, e := range entries {
		if ValidKey(e.Name()[:min(64, len(e.Name()))]) {
			n++
		}
	}
	return n
}

func TestStoreRoundTrip(t *testing.T) {
	s, now := newStore(t)
	if err := s.Put("p1", k1, Record{Name: "x", Host: "h", JobID: 3, DurationS: 9, Label: "g/a"}); err != nil {
		t.Fatal(err)
	}
	rec, ok := s.Get("p1", k1)
	if !ok || rec.Name != "x" || rec.Project != "p1" || !rec.Time.Equal(*now) {
		t.Fatalf("Get = %+v, %v", rec, ok)
	}
	if _, ok := s.Get("p2", k1); ok {
		t.Error("another project read it")
	}
	if _, ok := s.Get("p1", k2); ok {
		t.Error("a key that was never written hit")
	}
	if _, ok := s.Get("p1", "../x"); ok {
		t.Error("invalid key hit")
	}
	if err := s.Put("p1", "../x", Record{}); err == nil {
		t.Error("invalid key stored")
	}
}

func TestStoreRejectsARecordOfAnotherProject(t *testing.T) {
	s, _ := newStore(t)
	s.Put("p1", k1, Record{Name: "x"})
	// Copy p1's file into p2's directory: the record's own project no longer matches the directory's.
	b, _ := os.ReadFile(filepath.Join(s.ProjectDir("p1"), k1+".json"))
	os.MkdirAll(s.ProjectDir("p2"), 0o755)
	os.WriteFile(filepath.Join(s.ProjectDir("p2"), k1+".json"), b, 0o644)
	if _, ok := s.Get("p2", k1); ok {
		t.Error("a record that names another project answered")
	}
}

func TestStoreRetention(t *testing.T) {
	s, now := newStore(t)
	s.Put("p1", k1, Record{Name: "old"})
	*now = now.Add(Retention - time.Hour)
	s.Put("p1", k2, Record{Name: "mid"})
	if _, ok := s.Get("p1", k1); !ok {
		t.Fatal("a record inside the retention was lost")
	}
	*now = now.Add(2 * time.Hour) // k1 is now older than 14 d, k2 is not
	if _, ok := s.Get("p1", k1); ok {
		t.Error("a record past the retention still answers")
	}
	if _, ok := s.Get("p1", k2); !ok {
		t.Error("a record inside the retention was dropped")
	}
	if count(t, s, "p1") != 2 {
		t.Fatal("setup: expected both files on disk before the prune")
	}
	*now = now.Add(pruneEvery)
	s.Put("p1", key(1), Record{Name: "new"}) // the write prunes
	if _, err := os.Stat(filepath.Join(s.ProjectDir("p1"), k1+".json")); err == nil {
		t.Error("the old file was not pruned on write")
	}
	if _, err := os.Stat(filepath.Join(s.ProjectDir("p1"), k2+".json")); err != nil {
		t.Error("a file inside the retention was pruned")
	}
	if _, err := os.Stat(filepath.Join(s.ProjectDir("p1"), "stats.json")); err != nil {
		t.Error("the prune removed stats.json")
	}
}

func TestStoreMaxRecordsOldestGo(t *testing.T) {
	s, now := newStore(t)
	s.Max = 5
	var keys []string
	for i := 0; i < 8; i++ {
		*now = now.Add(time.Minute)
		keys = append(keys, key(i))
		s.Put("p1", keys[i], Record{Name: "n"})
		if i == 7 {
			continue
		}
	}
	// Writes are pruned at most every pruneEvery: force the last one to be due.
	*now = now.Add(pruneEvery)
	s.Put("p1", key(9), Record{Name: "n"})
	if n := count(t, s, "p1"); n != 5 {
		t.Fatalf("%d records, want the 5 newest", n)
	}
	for i, k := range keys[:4] {
		if _, err := os.Stat(filepath.Join(s.ProjectDir("p1"), k+".json")); err == nil {
			t.Errorf("record %d (oldest) survived", i)
		}
	}
	if _, err := os.Stat(filepath.Join(s.ProjectDir("p1"), keys[7]+".json")); err != nil {
		t.Error("a newer record was pruned")
	}
	// Another project is untouched by this project's cap.
	s.Put("p2", k1, Record{})
	if count(t, s, "p2") != 1 {
		t.Error("the other project lost a record")
	}
}

func TestStoreMaxArtifactBytesEvictsOldest(t *testing.T) {
	s, now := newStore(t)
	s.MaxArtifactBytes = 250 // fits two 100-byte artifacts, not three
	blob := bytes.Repeat([]byte("a"), 100)
	sum := sha256.Sum256(blob)
	sha := hex.EncodeToString(sum[:])

	put := func(k string) {
		t.Helper()
		if err := s.PutArtifact("p1", k, bytes.NewReader(blob), int64(len(blob)), sha); err != nil {
			t.Fatal(err)
		}
		if err := s.Put("p1", k, Record{Name: "build", ArtifactSHA256: sha, ArtifactSize: int64(len(blob))}); err != nil {
			t.Fatal(err)
		}
	}

	kA, kB, kC := key(1), key(2), key(3)
	put(kA)
	*now = now.Add(2 * time.Minute)
	put(kB)
	// Touch kA via OpenArtifact so kB becomes the oldest used artifact.
	*now = now.Add(2 * time.Minute)
	f, _, err := s.OpenArtifact("p1", kA)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	*now = now.Add(pruneEvery)
	put(kC) // triggers prune: 300B > 250B -> kB should be evicted, kA and kC kept

	if _, _, err := s.OpenArtifact("p1", kB); err == nil {
		t.Error("oldest unused artifact kB survived cap")
	}
	if _, ok := s.Peek("p1", kB); ok {
		t.Error("record for evicted artifact kB survived cap")
	}
	for _, k := range []string{kA, kC} {
		f, _, err := s.OpenArtifact("p1", k)
		if err != nil {
			t.Errorf("expected artifact %s to survive: %v", k[:8], err)
			continue
		}
		f.Close()
		if _, ok := s.Peek("p1", k); !ok {
			t.Errorf("expected record %s to survive", k[:8])
		}
	}
}
