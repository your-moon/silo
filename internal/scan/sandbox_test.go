package scan

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSandboxFileRoundTripAndClear(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if got := ReadSandbox(dir); got != nil {
		t.Fatal(got)
	}
	p := []string{"clean root /a not in the sandbox: re-run install.sh"}
	if err := WriteSandbox(dir, p, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := ReadSandbox(dir); len(got) != 1 || got[0] != p[0] {
		t.Fatalf("%v", got)
	}
	if err := WriteSandbox(dir, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, SandboxFile)); err == nil {
		t.Fatal("no problems must remove the file, so the page clears")
	}
	if err := WriteSandbox(dir, nil, time.Now()); err != nil {
		t.Fatalf("clearing twice: %v", err)
	}
	os.WriteFile(filepath.Join(dir, SandboxFile), []byte("{torn"), 0o644)
	if got := ReadSandbox(dir); got != nil {
		t.Fatalf("torn file: %v", got)
	}
}
