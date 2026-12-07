package push

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

func snap() *scan.Snapshot { return &scan.Snapshot{SchemaVersion: 1, Host: "h", Time: time.Now()} }

func TestRetriesServerErrorsThenSucceeds(t *testing.T) {
	var n atomic.Int32
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if n.Add(1) < 3 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(201)
	}))
	defer srv.Close()
	var sleeps []time.Duration
	c := &Client{URL: srv.URL, Token: "tok", Sleep: func(d time.Duration) { sleeps = append(sleeps, d) }}
	if err := c.Send(context.Background(), snap()); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 3 || gotAuth != "Bearer tok" || len(sleeps) != 2 || sleeps[1] <= sleeps[0] {
		t.Fatalf("attempts %d auth %q sleeps %v", n.Load(), gotAuth, sleeps)
	}
}

func TestGivesUpAfterThreeRetries(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(500) }))
	defer srv.Close()
	c := &Client{URL: srv.URL, Token: "t", Sleep: func(time.Duration) {}}
	if err := c.Send(context.Background(), snap()); err == nil || n.Load() != 4 {
		t.Fatalf("err %v attempts %d, want error after 1+3", err, n.Load())
	}
}

func TestClientErrorsAreFinal(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); http.Error(w, "token required", 401) }))
	defer srv.Close()
	c := &Client{URL: srv.URL, Token: "bad", Sleep: func(time.Duration) { t.Error("slept on a 401") }}
	if err := c.Send(context.Background(), snap()); err == nil || n.Load() != 1 {
		t.Fatalf("err %v attempts %d", err, n.Load())
	}
}

func TestUnreachableServerFailsWithoutPanic(t *testing.T) {
	c := &Client{URL: "http://127.0.0.1:1", Token: "t", Sleep: func(time.Duration) {}}
	if err := c.Send(context.Background(), snap()); err == nil {
		t.Fatal("expected error")
	}
}

func TestEndpointAndToken(t *testing.T) {
	for in, want := range map[string]string{"http://h:4180": "http://h:4180/api/v1/snapshots", "http://h:4180/": "http://h:4180/api/v1/snapshots", "http://h/x/y": "http://h/x/y"} {
		if got, err := Endpoint(in); err != nil || got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	for _, bad := range []string{"h:4180", "ftp://h", "http://"} {
		if _, err := Endpoint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	p := filepath.Join(t.TempDir(), "t")
	os.WriteFile(p, []byte("  abc\n"), 0o600)
	if tok, err := ReadToken(p); err != nil || tok != "abc" {
		t.Fatal(tok, err)
	}
	os.WriteFile(p, []byte("\n"), 0o600)
	if _, err := ReadToken(p); err == nil {
		t.Fatal("empty token accepted")
	}
}
