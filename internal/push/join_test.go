package push

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJoinSendsEnrollTokenAndHost(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/join" || r.Method != "POST" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(201)
		w.Write([]byte(`{"host":"h","token":"tok123"}`))
	}))
	defer ts.Close()
	tok, err := Join(context.Background(), ts.URL+"/", "enr", "h", true, nil)
	if err != nil || tok != "tok123" {
		t.Fatal(tok, err)
	}
	if got["enroll_token"] != "enr" || got["host"] != "h" || got["force"] != true {
		t.Fatalf("%v", got)
	}
}

func TestJoinRefusalsAreErrorsWithTheServersReason(t *testing.T) {
	for code, body := range map[int]string{401: "bad enroll token", 409: "already joined", 429: "too many", 404: "joining is not enabled"} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, body, code) }))
		_, err := Join(context.Background(), ts.URL, "x", "h", false, nil)
		ts.Close()
		if err == nil || !strings.Contains(err.Error(), body) {
			t.Errorf("%d: %v", code, err)
		}
	}
	if _, err := Join(context.Background(), "ftp://x", "x", "h", false, nil); err == nil {
		t.Error("bad URL accepted")
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); w.Write([]byte(`{}`)) }))
	defer ts.Close()
	if _, err := Join(context.Background(), ts.URL, "x", "h", false, nil); err == nil {
		t.Error("an answer without a token is an error")
	}
}

func TestWriteTokenIsPrivateAndReplacesAtomically(t *testing.T) {
	p := filepath.Join(t.TempDir(), "token")
	os.WriteFile(p, []byte("old\n"), 0o644)
	if err := WriteToken(p, "new"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	fi, _ := os.Stat(p)
	if string(b) != "new\n" || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%q %v", b, fi.Mode())
	}
	if ents, _ := os.ReadDir(filepath.Dir(p)); len(ents) != 1 {
		t.Fatalf("temp file left behind: %v", ents)
	}
	if err := WriteToken(filepath.Join(t.TempDir(), "no", "dir", "token"), "x"); err == nil {
		t.Fatal("writing into a missing directory must fail, not panic")
	}
}
