package apply

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func noMounts(string) ([]string, error) { return nil, nil }

func write(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyDirKeepsTheDirectoryAndItsMode(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache")
	write(t, filepath.Join(dir, "a"), 10)
	write(t, filepath.Join(dir, "sub", "deep", "b"), 10)
	if err := os.Mkdir(filepath.Join(dir, "emptysub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(dir)
	if err := emptyDir(dir, noMounts); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("the directory itself must survive: %v", err)
	}
	if after.Mode() != before.Mode() || !os.SameFile(before, after) {
		t.Fatalf("mode or identity changed: %v -> %v", before.Mode(), after.Mode())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("children left: %v", ents)
	}
}

func TestEmptyDirNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	write(t, filepath.Join(outside, "keep.txt"), 5)
	write(t, filepath.Join(root, "outside-file"), 5)
	dir := filepath.Join(root, "cache")
	write(t, filepath.Join(dir, "x"), 1)
	if err := os.Symlink(filepath.Join(root, "outside-file"), filepath.Join(dir, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link-to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "sub", "nested-link")); err != nil {
		t.Fatal(err)
	}
	if err := emptyDir(dir, noMounts); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(outside, "keep.txt"), filepath.Join(root, "outside-file")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("a symlink was followed, %s is gone: %v", p, err)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("links must be removed themselves: %v", ents)
	}
}

func TestEmptyDirRefusals(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	write(t, filepath.Join(real, "f"), 1)
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := emptyDir(link, noMounts); err == nil || !strings.Contains(err.Error(), "not a plain directory") {
		t.Fatalf("symlink root: %v", err)
	}
	file := filepath.Join(root, "file")
	write(t, file, 1)
	if err := emptyDir(file, noMounts); err == nil {
		t.Fatal("a file is not a directory")
	}
	mounted := func(p string) ([]string, error) { return []string{filepath.Join(p, "mnt")}, nil }
	if err := emptyDir(real, mounted); err == nil || !strings.Contains(err.Error(), "mount below it") {
		t.Fatalf("mount below: %v", err)
	}
	if _, err := os.Stat(filepath.Join(real, "f")); err != nil {
		t.Fatal("nothing may be deleted when a mount is below")
	}
	if err := emptyDir(real, func(string) ([]string, error) { return nil, os.ErrPermission }); err == nil {
		t.Fatal("an unreadable mount table must refuse")
	}
	if _, err := os.Stat(filepath.Join(real, "f")); err != nil {
		t.Fatal("nothing may be deleted when mounts cannot be checked")
	}
}

var evictNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func age(t *testing.T, p string, d time.Duration) {
	t.Helper()
	at := evictNow.Add(-d)
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestEvictChildrenDeletesByNewestInsideAndKeepsTheRoot(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "cache")
	write(t, filepath.Join(root, "old/a"), 10)
	write(t, filepath.Join(root, "six/a"), 10)
	write(t, filepath.Join(root, "live/old"), 10)
	write(t, filepath.Join(root, "live/deep/new"), 10)
	write(t, filepath.Join(root, "eight"), 10)
	age(t, filepath.Join(root, "old/a"), 40*24*h)
	age(t, filepath.Join(root, "old"), 40*24*h)
	age(t, filepath.Join(root, "six/a"), 6*24*h)
	age(t, filepath.Join(root, "six"), 6*24*h)
	age(t, filepath.Join(root, "live/old"), 40*24*h)
	age(t, filepath.Join(root, "live/deep/new"), 1*h)
	age(t, filepath.Join(root, "live/deep"), 40*24*h)
	age(t, filepath.Join(root, "live"), 40*24*h)
	age(t, filepath.Join(root, "eight"), 8*24*h)
	before, _ := os.Stat(root)
	if err := evictDir(root, "children", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"old": false, "eight": false, "six": true, "live": true} {
		if exists(filepath.Join(root, p)) != want {
			t.Errorf("%s exists=%v, want %v (a unit idle 6d must survive a 7d cutoff; a live file keeps its whole child)", p, !want, want)
		}
	}
	after, err := os.Stat(root)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("the root must survive")
	}
}

func TestEvictFilesByOwnMtimeRemovesOnlyDirsItEmptiedNeverTheRoot(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "gocache")
	write(t, filepath.Join(root, "aa/old1"), 10)
	write(t, filepath.Join(root, "aa/deep/old2"), 10)
	write(t, filepath.Join(root, "bb/old3"), 10)
	write(t, filepath.Join(root, "bb/young"), 10)
	write(t, filepath.Join(root, "cc/six"), 10)
	if err := os.MkdirAll(filepath.Join(root, "empty-before"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"aa/old1", "aa/deep/old2", "bb/old3"} {
		age(t, filepath.Join(root, p), 20*24*h)
	}
	age(t, filepath.Join(root, "bb/young"), 1*h)
	age(t, filepath.Join(root, "cc/six"), 6*24*h)
	if err := evictDir(root, "files", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"aa": false, "aa/deep": false, "bb/old3": false, "bb/young": true, "bb": true,
		"cc/six": true, "empty-before": true} {
		if exists(filepath.Join(root, p)) != want {
			t.Errorf("%s exists=%v, want %v", p, !want, want)
		}
	}
	if !exists(root) {
		t.Fatal("files mode must never remove the root itself")
	}
	// everything old, a file straight under the root too: the root still stays
	os.Remove(filepath.Join(root, "empty-before"))
	write(t, filepath.Join(root, "top"), 10)
	age(t, filepath.Join(root, "top"), 30*24*h)
	age(t, filepath.Join(root, "bb/young"), 30*24*h)
	age(t, filepath.Join(root, "cc/six"), 30*24*h)
	if err := evictDir(root, "files", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil || !exists(root) {
		t.Fatalf("root gone or error: %v", err)
	}
}

func TestEvictNeverFollowsSymlinksAndRefusesMounts(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "c")
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, "precious"), 10)
	age(t, filepath.Join(outside, "precious"), 90*24*h)
	age(t, outside, 90*24*h)
	write(t, filepath.Join(root, "real/a"), 10)
	age(t, filepath.Join(root, "real/a"), 40*24*h)
	age(t, filepath.Join(root, "real"), 40*24*h)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"children", "files"} {
		if err := evictDir(root, mode, evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
			t.Fatal(err)
		}
		if !exists(filepath.Join(outside, "precious")) {
			t.Fatalf("%s: followed a symlink out of the cache", mode)
		}
	}
	if err := evictDir(root, "children", evictNow, evictNow, func(string) ([]string, error) { return []string{root + "/mnt"}, nil }); err == nil || !strings.Contains(err.Error(), "mount") {
		t.Errorf("mount below not refused: %v", err)
	}
	if err := evictDir(filepath.Join(root, "link"), "files", evictNow, evictNow, noMounts); err == nil {
		t.Error("a symlink as the root must be refused")
	}
	if err := evictDir(root, "sideways", evictNow, evictNow, noMounts); err == nil {
		t.Error("unknown mode accepted")
	}
}

func TestEvictKeepsFilesReadAfterTheCutoff(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "registry")
	write(t, filepath.Join(root, "crates/hot.crate"), 10)
	write(t, filepath.Join(root, "crates/cold.crate"), 10)
	age(t, filepath.Join(root, "crates/cold.crate"), 30*24*h)
	// written 30 days ago, read 2 hours ago
	if err := os.Chtimes(filepath.Join(root, "crates/hot.crate"), evictNow.Add(-2*h), evictNow.Add(-30*24*h)); err != nil {
		t.Fatal(err)
	}
	if err := evictDir(root, "files", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(root, "crates/hot.crate")) || exists(filepath.Join(root, "crates/cold.crate")) {
		t.Fatal("files mode: a file read after the cutoff must stay, an untouched one must go")
	}
	// children mode: a unit whose only recent sign of use is a read stays, an untouched one goes
	kids := filepath.Join(t.TempDir(), "target")
	write(t, filepath.Join(kids, "hot/lib.rlib"), 10)
	write(t, filepath.Join(kids, "cold/lib.rlib"), 10)
	old := evictNow.Add(-30 * 24 * h)
	os.Chtimes(filepath.Join(kids, "hot/lib.rlib"), evictNow.Add(-2*h), old)
	os.Chtimes(filepath.Join(kids, "cold/lib.rlib"), old, old)
	os.Chtimes(filepath.Join(kids, "hot"), old, old)
	os.Chtimes(filepath.Join(kids, "cold"), old, old)
	if err := evictDir(kids, "children", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(kids, "hot/lib.rlib")) || exists(filepath.Join(kids, "cold")) {
		t.Fatal("children mode: a child read after the cutoff must stay, an untouched one must go")
	}
}

// checkout lays down one git checkout (a .git directory plus a source file), every file and directory in it
// idle for d.
func checkout(t *testing.T, dir string, d time.Duration) {
	t.Helper()
	write(t, filepath.Join(dir, ".git/HEAD"), 10)
	write(t, filepath.Join(dir, "src/main.go"), 10)
	for _, p := range []string{".git/HEAD", "src/main.go", ".git", "src", "."} {
		age(t, filepath.Join(dir, p), d)
	}
}

// The runner layout: builds/<token>/<slot>/<namespace...>/<project>, namespaces nest to any depth.
func TestEvictCheckoutsRemovesStaleCheckoutsAtAnyDepthAndKeepsTheirFreshSiblings(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "builds", "tok")
	stale, fresh := 20*24*h, 1*h
	checkout(t, filepath.Join(root, "0/acme/platform/api"), stale)
	checkout(t, filepath.Join(root, "0/acme/platform/web"), fresh) // same slot, same namespace
	checkout(t, filepath.Join(root, "0/acme/mobile/app"), stale)   // its parent goes with it
	checkout(t, filepath.Join(root, "0/a/b/c/project"), stale)     // four namespaces deep
	checkout(t, filepath.Join(root, "1/acme/platform/api"), fresh)
	checkout(t, filepath.Join(root, "1/other/ns/proj"), stale)
	checkout(t, filepath.Join(root, "2/solo/proj"), stale)         // the slot ends up empty and stays
	write(t, filepath.Join(root, "1/keepns/notes/readme.txt"), 10) // no .git: never a unit
	age(t, filepath.Join(root, "1/keepns/notes/readme.txt"), stale)
	// a submodule inside a stale checkout is part of it, not a unit of its own
	write(t, filepath.Join(root, "0/acme/platform/api/vendor/sub/.git"), 10)
	age(t, filepath.Join(root, "0/acme/platform/api/vendor/sub/.git"), stale)
	age(t, filepath.Join(root, "0/acme/platform/api/vendor/sub"), stale)
	age(t, filepath.Join(root, "0/acme/platform/api/vendor"), stale)
	age(t, filepath.Join(root, "0/acme/platform/api"), stale)

	if err := evictDir(root, "checkouts", evictNow.Add(-7*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{
		"0/acme/platform/api":             false,
		"0/acme/platform/web/.git/HEAD":   true,
		"0/acme/platform/web/src/main.go": true,
		"0/acme/platform":                 true, // still holds admin
		"0/acme/mobile":                   false,
		"0/a":                             false,
		"0":                               true, // a slot directory is never removed
		"1/acme/platform/api/.git/HEAD":   true,
		"1/other":                         false,
		"1/keepns/notes/readme.txt":       true,
		"2/solo":                          false,
		"2":                               true,
	} {
		if exists(filepath.Join(root, p)) != want {
			t.Errorf("%s exists=%v, want %v", p, !want, want)
		}
	}
	if !exists(root) {
		t.Fatal("the cache path itself must stay")
	}
}

func TestEvictCheckoutsNeverFollowsASymlinkedCheckout(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "tok")
	outside := filepath.Join(t.TempDir(), "outside")
	checkout(t, outside, 90*24*h)
	if err := os.MkdirAll(filepath.Join(root, "0/ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "0/ns/linked")); err != nil {
		t.Fatal(err)
	}
	if err := evictDir(root, "checkouts", evictNow, evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(outside, ".git/HEAD")) {
		t.Fatal("followed a symlink out of the cache")
	}
}

// A CI job that owns a directory below the cache swaps it for a symlink between the scan and the delete. The
// delete must not follow it: nothing outside the cache root may go. The hook runs right before the delete and
// does the swap, which is the moment a race would.

// swapForSymlink replaces the directory dir by a symlink to target.
func swapForSymlink(t *testing.T, dir, target string) {
	t.Helper()
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
}

func onceBeforeDelete(t *testing.T, rel string, swap func()) {
	t.Helper()
	done := false
	hookBeforeDelete = func(got string) {
		if got == rel && !done {
			done = true
			swap()
		}
	}
	t.Cleanup(func() { hookBeforeDelete = nil })
}

func TestEvictFilesNeverFollowsAParentSwappedForASymlink(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "cache")
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(root, "a/b/old"), 10)
	age(t, filepath.Join(root, "a/b/old"), 40*24*h)
	write(t, filepath.Join(outside, "old"), 10)
	age(t, filepath.Join(outside, "old"), 40*24*h)
	onceBeforeDelete(t, "a/b/old", func() { swapForSymlink(t, filepath.Join(root, "a/b"), outside) })
	evictDir(root, "files", evictNow.Add(-30*24*h), evictNow, noMounts) // the refused delete is an error, which is fine
	if !exists(filepath.Join(outside, "old")) {
		t.Fatal("deleted a file outside the cache root through a symlinked parent")
	}
}

func TestEvictCheckoutsNeverFollowsAParentSwappedForASymlink(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "tok")
	outside := filepath.Join(t.TempDir(), "outside")
	checkout(t, filepath.Join(root, "0/ns/proj"), 90*24*h)
	checkout(t, filepath.Join(outside, "proj"), 90*24*h)
	onceBeforeDelete(t, "0/ns/proj", func() { swapForSymlink(t, filepath.Join(root, "0/ns"), outside) })
	evictDir(root, "checkouts", evictNow.Add(-30*24*h), evictNow, noMounts)
	if !exists(filepath.Join(outside, "proj/.git/HEAD")) {
		t.Fatal("deleted a checkout outside the cache root through a symlinked parent")
	}
}

func TestEmptyDirNeverFollowsAPathSwappedForASymlink(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "cache")
	outside := filepath.Join(base, "outside")
	write(t, filepath.Join(dir, "mine"), 10)
	write(t, filepath.Join(outside, "theirs"), 10)
	// between the Lstat that says "plain directory" and the open, the directory becomes a symlink
	hookAfterLstat = func() { swapForSymlink(t, dir, outside) }
	t.Cleanup(func() { hookAfterLstat = nil })
	if err := emptyDir(dir, noMounts); err == nil {
		t.Fatal("a directory swapped for a symlink was emptied without an error")
	}
	if !exists(filepath.Join(outside, "theirs")) {
		t.Fatal("emptied the directory a symlink pointed to")
	}
}

func TestEvictChildrenNeverFollowsAChildSwappedForASymlink(t *testing.T) {
	h := time.Hour
	root := filepath.Join(t.TempDir(), "cache")
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(root, "unit/f"), 10)
	age(t, filepath.Join(root, "unit/f"), 40*24*h)
	age(t, filepath.Join(root, "unit"), 40*24*h)
	write(t, filepath.Join(outside, "keep"), 10)
	onceBeforeDelete(t, "unit", func() { swapForSymlink(t, filepath.Join(root, "unit"), outside) })
	if err := evictDir(root, "children", evictNow.Add(-30*24*h), evictNow, noMounts); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(outside, "keep")) {
		t.Fatal("followed the swapped child out of the cache")
	}
}

func TestEvictChildrenProtectsFreshSymlinkAndFilesRespectsCtx(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cache")
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, "f"), 10)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "fresh-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	// Cutoff is 2h ago; a just-created symlink must survive protect-recent.
	if err := evictDir(root, "children", time.Now().Add(-2*time.Hour), time.Now(), noMounts); err != nil {
		t.Fatal(err)
	}
	if !exists(link) {
		t.Fatal("fresh symlink was deleted despite protect-recent cutoff")
	}
	// Cancelled context stops evictFiles immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	write(t, filepath.Join(root, "old/a"), 10)
	age(t, filepath.Join(root, "old/a"), 40*24*time.Hour)
	if err := evictDirCtx(ctx, root, "files", evictNow.Add(-time.Hour), evictNow, noMounts); err == nil {
		t.Fatal("expected context.Canceled error")
	}
	if !exists(filepath.Join(root, "old/a")) {
		t.Fatal("file deleted despite cancelled context")
	}
}
