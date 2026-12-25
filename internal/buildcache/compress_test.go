package buildcache

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testKey = strings.Repeat("ab", 16)

func random(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

func entryPath(s *Store, ns, proto, key string) string {
	return filepath.Join(s.Dir, ns, proto, key[:2], key)
}

func mustRead(t *testing.T, s *Store, key string) []byte {
	t.Helper()
	r, n, err := s.Open("p1", "go", key)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil || int64(len(b)) != n {
		t.Fatalf("read %d of %d: %v", len(b), n, err)
	}
	return b
}

// onlyFile checks that the store holds this one file: no temporary, no sidecar.
func onlyFile(t *testing.T, s *Store, want string) {
	t.Helper()
	filepath.WalkDir(s.Dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && p != want {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
}

func mustBeCompressed(t *testing.T, path string) {
	t.Helper()
	if b, err := os.ReadFile(path); err != nil || !bytes.HasPrefix(b, []byte(gzMagic)) {
		t.Fatalf("%s is not stored compressed (%v)", path, err)
	}
}

func TestStoreCompressesOnlyWhatShrinks(t *testing.T) {
	text := bytes.Repeat([]byte("compiled package "), 50_000) // 850 KB: longer than the sample
	// the first 64 KiB shrink by a few bytes, the 48 blocks after them grow by more
	grows := append(append(bytes.Repeat([]byte("a"), 80), random(sampleLen-80)...), random(3<<20)...)
	for name, tc := range map[string]struct {
		body       []byte
		compressed bool
	}{
		"empty":                    {nil, false},
		"small":                    {bytes.Repeat([]byte("a"), gzipMinBytes-1), false},
		"just long enough":         {bytes.Repeat([]byte("a"), gzipMinBytes), true},
		"text":                     {text, true},
		"exactly the sample":       {text[:sampleLen], true},
		"random":                   {random(300_000), false},
		"random, small":            {random(2000), false},
		"compresses at first only": {grows, false},
		"starts with the magic":    {[]byte(gzMagic + "but is an entry"), true},
		"is itself a stored entry": {append(gzHeader(5), random(5000)...), true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, size := range []int64{int64(len(tc.body)), -1} {
				s := NewStore(t.TempDir(), 64<<20)
				s.Stats() // from here on the totals are kept by Put
				if err := s.Put("p1", "go", testKey, bytes.NewReader(tc.body), size); err != nil {
					t.Fatal(err)
				}
				p := entryPath(s, "p1", "go", testKey)
				disk, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if got := bytes.HasPrefix(disk, []byte(gzMagic)); got != tc.compressed {
					t.Fatalf("compressed %v, want %v (%d bytes on disk of %d)", got, tc.compressed, len(disk), len(tc.body))
				}
				if !tc.compressed && !bytes.Equal(disk, tc.body) {
					t.Fatal("a plain entry must be the bytes themselves")
				}
				if tc.compressed && binary.BigEndian.Uint64(disk[8:16]) != uint64(len(tc.body)) {
					t.Fatalf("header %x", disk[:16])
				}
				if n, err := s.Stat("p1", "go", testKey); err != nil || n != int64(len(tc.body)) {
					t.Fatalf("Stat %d %v, want the uncompressed %d", n, err, len(tc.body))
				}
				if !bytes.Equal(mustRead(t, s, testKey), tc.body) {
					t.Fatal("body changed")
				}
				onlyFile(t, s, p)
				if u := s.walk()[nsProto{"p1", "go"}]; u.entries != 1 || u.bytes != int64(len(disk)) || s.use[nsProto{"p1", "go"}] != u {
					t.Fatalf("usage kept %+v, walked %+v, on disk %d", s.use[nsProto{"p1", "go"}], u, len(disk))
				}
			}
		})
	}
}

func TestStoreReadsEntriesFromBeforeCompression(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	for name, body := range map[string][]byte{"text": bytes.Repeat([]byte("old "), 5000), "short": []byte("x"), "empty": {}, "part of the magic": []byte(gzMagic[:5])} {
		p := entryPath(s, "p1", "go", testKey)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if n, err := s.Stat("p1", "go", testKey); err != nil || n != int64(len(body)) {
			t.Errorf("%s: Stat %d %v", name, n, err)
		}
		if !bytes.Equal(mustRead(t, s, testKey), body) {
			t.Errorf("%s: body changed", name)
		}
	}
	// the next PUT of an old entry replaces it by a compressed one, in the same file
	p, body := entryPath(s, "p1", "go", testKey), bytes.Repeat([]byte("old "), 5000)
	os.WriteFile(p, body, 0o644)
	if err := s.Put("p1", "go", testKey, bytes.NewReader(body), -1); err != nil {
		t.Fatal(err)
	}
	mustBeCompressed(t, p)
	if !bytes.Equal(mustRead(t, s, testKey), body) {
		t.Error("body changed by the new PUT")
	}
}

func TestStoreCorruptEntryIsAMissUntilTheNextPut(t *testing.T) {
	body := bytes.Repeat([]byte("entry "), 5000)
	for name, damage := range map[string]func([]byte) []byte{
		"another size":  func(b []byte) []byte { b[15]++; return b },
		"absurd size":   func(b []byte) []byte { b[8] = 0xff; return b },
		"cut off":       func(b []byte) []byte { return b[:len(b)-3] },
		"header only":   func(b []byte) []byte { return b[:gzHeaderLen] },
		"half a header": func(b []byte) []byte { return b[:10] },
		"no gzip":       func(b []byte) []byte { b[gzHeaderLen] = 0; return b },
	} {
		t.Run(name, func(t *testing.T) {
			s := NewStore(t.TempDir(), 1<<20)
			if err := s.Put("p1", "go", testKey, bytes.NewReader(body), -1); err != nil {
				t.Fatal(err)
			}
			p := entryPath(s, "p1", "go", testKey)
			b, _ := os.ReadFile(p)
			os.WriteFile(p, damage(b), 0o644)
			if _, _, err := s.Open("p1", "go", testKey); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Open: %v", err)
			}
			if _, err := s.Stat("p1", "go", testKey); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Stat: %v (a client asks before it uploads again)", err)
			}
			// a namespace further on still answers
			s.Put("p2", "go", testKey, bytes.NewReader(body), -1)
			if r, _, err := s.OpenFirst([]string{"p1", "p2"}, "go", testKey); err != nil {
				t.Fatalf("fallback: %v", err)
			} else {
				r.Close()
			}
			if err := s.Put("p1", "go", testKey, bytes.NewReader(body), -1); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(mustRead(t, s, testKey), body) {
				t.Fatal("not repaired")
			}
		})
	}
	// damage inside the stream shows when it is read, never as wrong bytes without an error
	s := NewStore(t.TempDir(), 1<<20)
	s.Put("p1", "go", testKey, bytes.NewReader(body), -1)
	p := entryPath(s, "p1", "go", testKey)
	b, _ := os.ReadFile(p)
	b[len(b)-gzTrailerLen] ^= 0xff // the CRC
	os.WriteFile(p, b, 0o644)
	r, _, err := s.Open("p1", "go", testKey)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("a bad checksum must be an error")
	}
}

func TestStoreCapIsOnTheUncompressedSize(t *testing.T) {
	const limit = 200_000
	s := NewStore(t.TempDir(), limit)
	zeros := make([]byte, limit+1) // a few hundred bytes compressed
	for _, size := range []int64{limit + 1, -1} {
		if err := s.Put("p1", "go", testKey, bytes.NewReader(zeros), size); !errors.Is(err, ErrTooLarge) {
			t.Errorf("size %d: %v", size, err)
		}
	}
	if err := s.Put("p1", "go", testKey, bytes.NewReader(zeros[:limit-1]), limit); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("shorter than declared: %v", err)
	}
	onlyFile(t, s, "")
	if err := s.Put("p1", "go", testKey, bytes.NewReader(zeros[:limit]), -1); err != nil {
		t.Errorf("exactly the cap: %v", err)
	}
	mustBeCompressed(t, entryPath(s, "p1", "go", testKey))
}

func TestStoreCompressedHitTouchesMtime(t *testing.T) {
	s := NewStore(t.TempDir(), 1<<20)
	s.Put("p1", "go", testKey, bytes.NewReader(make([]byte, 50_000)), -1)
	p := entryPath(s, "p1", "go", testKey)
	mustBeCompressed(t, p)
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(p, old, old)
	s.Stat("p1", "go", testKey)
	if fi, _ := os.Stat(p); time.Since(fi.ModTime()) < time.Hour {
		t.Fatal("Stat must not touch")
	}
	mustRead(t, s, testKey)
	if fi, _ := os.Stat(p); time.Since(fi.ModTime()) > time.Minute {
		t.Fatalf("a hit must touch the mtime, it is %v", fi.ModTime())
	}
}

func TestAcceptsGzip(t *testing.T) {
	for h, want := range map[string]bool{"": false, "gzip": true, "GZIP": true, "br, gzip;q=0.5": true, "gzip;q=0": false, "gzip; q=0.0": false, "identity": false, "xgzip": false} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", h)
		if acceptsGzip(r) != want {
			t.Errorf("%q: %v", h, !want)
		}
	}
}

func TestIsStreamPath(t *testing.T) {
	for p, want := range map[string]bool{"/gradle/cache/k": true, "/go/cache/k": true, "/go/cache/action/k": true, "/v8/artifacts/h": true, "/sccache/a/b": true,
		"/cas/k": true, "/ac/k": true, "/": false, "/caches": false, "/api/v1/snapshots": false, "/accounts": false} {
		if IsStreamPath(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}

// do sends one request without the transport's own gzip, so a test sees what is on the wire.
func do(t *testing.T, method, url string, header map[string]string, body []byte) (*http.Response, []byte) {
	t.Helper()
	r, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		r.Header.Set(k, v)
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, b
}

func TestStoredGzipIsSentAsItIs(t *testing.T) {
	ts, svc := newCacheServer(t, map[string]fakeJob{"tA": {ID: 1}}, 1<<20)
	text := bytes.Repeat([]byte("artifact "), 20_000)
	for _, path := range []string{"/go/cache/", "/v8/artifacts/", "/cas/", "/gradle/cache/"} {
		url := ts.URL + path + testKey
		if resp, _ := do(t, "PUT", url, map[string]string{"JOB-TOKEN": "tA"}, text); resp.StatusCode != 201 {
			t.Fatalf("%s PUT %d", path, resp.StatusCode)
		}
		resp, wire := do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA", "Accept-Encoding": "gzip"}, nil)
		if resp.Header.Get("Content-Encoding") != "gzip" || resp.ContentLength != int64(len(wire)) || resp.Header.Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s gzip GET: %v", path, resp.Header)
		}
		proto, key := map[string]string{"/go/cache/": "go", "/v8/artifacts/": "turbo", "/cas/": "cas", "/gradle/cache/": "gradle"}[path], testKey
		if path == "/cas/" {
			key = "cas-" + key
		}
		if disk, _ := os.ReadFile(entryPath(svc.Store, "p1", proto, key)); !bytes.Equal(disk[gzHeaderLen:], wire) {
			t.Errorf("%s: the wire has other bytes than the disk", path)
		}
		if zr, err := gzip.NewReader(bytes.NewReader(wire)); err != nil {
			t.Error(err)
		} else if b, err := io.ReadAll(zr); err != nil || !bytes.Equal(b, text) {
			t.Errorf("%s: %v", path, err)
		}
		resp, b := do(t, "GET", url, map[string]string{"JOB-TOKEN": "tA"}, nil)
		if resp.Header.Get("Content-Encoding") != "" || resp.ContentLength != int64(len(text)) || !bytes.Equal(b, text) {
			t.Errorf("%s plain GET: %v", path, resp.Header)
		}
		if resp, _ := do(t, "HEAD", url, map[string]string{"JOB-TOKEN": "tA"}, nil); resp.ContentLength != int64(len(text)) {
			t.Errorf("%s HEAD: %d", path, resp.ContentLength)
		}
	}
	// an entry that did not shrink is not compressed for the wire either
	blob := random(50_000)
	do(t, "PUT", ts.URL+"/go/cache/"+testKey, map[string]string{"JOB-TOKEN": "tA"}, blob)
	if resp, b := do(t, "GET", ts.URL+"/go/cache/"+testKey, map[string]string{"JOB-TOKEN": "tA", "Accept-Encoding": "gzip"}, nil); resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(b, blob) {
		t.Errorf("random blob: %v", resp.Header)
	}
}
