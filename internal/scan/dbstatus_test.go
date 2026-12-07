package scan

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDBStatusRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if ReadDBStatus(dir) != nil {
		t.Fatal("a host without the daemon has no status")
	}
	in := &DBStatus{Time: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC), Engine: "postgres:18", Running: true, Hits: 2,
		Templates: []DBTemplate{{Name: "tpl_aaaaaaaaaaaa", Key: "aaaaaaaaaaaa", Size: 7}}}
	if err := WriteDBStatus(dir, in); err != nil {
		t.Fatal(err)
	}
	out := ReadDBStatus(dir)
	if out == nil || out.Engine != "postgres:18" || out.Hits != 2 || len(out.Templates) != 1 || out.Templates[0].Size != 7 {
		t.Fatalf("%+v", out)
	}
	os.WriteFile(filepath.Join(dir, DBStatusFile), []byte("{broken"), 0o644)
	if ReadDBStatus(dir) != nil {
		t.Fatal("an unreadable status must read as none")
	}
}
