package memo

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkKeyBackendRepo measures key gathering on a real 7k-file repository. SILO_BENCH_REPO is a git
// repository to clone locally into a temp dir (the original is never touched); the benchmark is skipped
// without it. "fresh" is a clone as it comes out of git (its files are as new as its index, so git re-hashes them
// for `ls-files -m`, like a CI job's fresh checkout), "settled" one whose files are an hour older and whose
// index was refreshed.
func BenchmarkKeyBackendRepo(b *testing.B) {
	src := os.Getenv("SILO_BENCH_REPO")
	if src == "" {
		b.Skip("set SILO_BENCH_REPO to a git repository")
	}
	for _, mode := range []string{"fresh", "settled"} {
		b.Run(mode, func(b *testing.B) {
			dir := b.TempDir()
			if out, err := exec.Command("git", "clone", "-q", "--local", src, dir).CombinedOutput(); err != nil {
				b.Fatalf("clone: %v: %s", err, out)
			}
			if mode == "settled" {
				mt := time.Now().Add(-time.Hour)
				out, err := exec.Command("git", "-C", dir, "ls-files", "-z").Output()
				if err != nil {
					b.Fatal(err)
				}
				for _, p := range bytes.Split(out, []byte{0}) {
					if len(p) > 0 {
						os.Chtimes(filepath.Join(dir, string(p)), mt, mt)
					}
				}
			}
			if mode == "settled" { // the index learns the new timestamps: nothing is racy or stat-dirty
				exec.Command("git", "-C", dir, "update-index", "-q", "--refresh").Run()
			}
			o := Options{Dir: dir, Name: "unit", Argv: []string{"go", "test"}, Getenv: func(k string) string {
				if k == "CI_PROJECT_DIR" {
					return dir // ignored by builds that do not know it
				}
				return ""
			}}
			o.defaults()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if key, _, why := o.key(context.Background()); key == "" {
					b.Fatal(why)
				}
			}
		})
	}
}
