package memo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func base() Inputs {
	return Inputs{
		Name: "test", Argv: []string{"go", "test", "./..."}, Project: "grp/app", Globs: []string{"**"},
		Files:  []FileID{{"a.go", "g:100644:aaa:0"}, {"b/c.go", "g:100644:bbb:0"}},
		Env:    []KV{{"GOFLAGS", "-race"}},
		Images: []KV{{"golang:1.25", "sha256:111"}},
	}
}

func TestKeyChangesWithEachInput(t *testing.T) {
	ref := Key(base())
	if Key(base()) != ref {
		t.Fatal("same inputs, different key")
	}
	cases := map[string]func(*Inputs){
		"name":          func(i *Inputs) { i.Name = "lint" },
		"argv":          func(i *Inputs) { i.Argv = []string{"go", "test", "./internal/..."} },
		"argv split":    func(i *Inputs) { i.Argv = []string{"go", "test ./..."} },
		"argv joined":   func(i *Inputs) { i.Argv = []string{"go", "test", "./...;x"} },
		"argv semi":     func(i *Inputs) { i.Argv = []string{"go;test", "./..."} },
		"project":       func(i *Inputs) { i.Project = "grp/other" },
		"glob set":      func(i *Inputs) { i.Globs = []string{"**", "docs/**"} },
		"file content":  func(i *Inputs) { i.Files[0].ID = "g:100644:ccc:0" },
		"file path":     func(i *Inputs) { i.Files[0].Path = "z.go" },
		"file added":    func(i *Inputs) { i.Files = append(i.Files, FileID{"d.go", "g:100644:ddd:0"}) },
		"file removed":  func(i *Inputs) { i.Files = i.Files[:1] },
		"dirty file":    func(i *Inputs) { i.Files[0].ID = "c:deadbeef" },
		"env value":     func(i *Inputs) { i.Env[0].Value = "" },
		"env unset":     func(i *Inputs) { i.Env[0].Value = "\x00unset" },
		"env name":      func(i *Inputs) { i.Env[0].Name = "GOFLAG" },
		"env dropped":   func(i *Inputs) { i.Env = nil },
		"image digest":  func(i *Inputs) { i.Images[0].Value = "sha256:222" },
		"image name":    func(i *Inputs) { i.Images[0].Name = "golang:1.24" },
		"image dropped": func(i *Inputs) { i.Images = nil },
	}
	seen := map[string]string{ref: "base"}
	for name, mut := range cases {
		in := base()
		in.Files = append([]FileID(nil), in.Files...)
		in.Env = append([]KV(nil), in.Env...)
		in.Images = append([]KV(nil), in.Images...)
		mut(&in)
		k := Key(in)
		if other, dup := seen[k]; dup {
			t.Errorf("%s gives the same key as %s", name, other)
		}
		seen[k] = name
	}
}

// The key of a step without --out is what it was before outputs existed: computed with the code of commit 639f429.
// If this changes, every record on every server stops hitting.
func TestKeyWithoutOutputsIsUnchanged(t *testing.T) {
	const want = "3f8f9df95a97aa22e05bb78a04493e0de472e9127f5033dabec443977080ee18"
	in := base()
	for _, outs := range [][]string{nil, {}} {
		in.Outputs = outs
		if got := Key(in); got != want {
			t.Errorf("Key with outputs %#v = %s, want %s", outs, got, want)
		}
	}
}

func TestKeyOutputs(t *testing.T) {
	key := func(outs ...string) string { in := base(); in.Outputs = outs; return Key(in) }
	if key("web/dist") == key() || key("web/dist") == key("gen") || key("a", "b") == key("ab") {
		t.Error("the outputs must be part of the key")
	}
	outs := []string{"web/dist", "gen/api.go"}
	if key(outs...) != key("gen/api.go", "web/dist") {
		t.Error("the order of --out changed the key")
	}
	if outs[0] != "web/dist" {
		t.Error("Key sorted the caller's slice")
	}
}

func TestKeyIgnoresListOrder(t *testing.T) {
	a := base()
	b := base()
	b.Files = []FileID{a.Files[1], a.Files[0]}
	if Key(a) != Key(b) {
		t.Fatal("file order changed the key")
	}
}

func TestMatch(t *testing.T) {
	yes := map[string][]string{
		"**":           {"a.go", "x/y/z.go"},
		"*.go":         {"a.go"},
		"src":          {"src/a.go", "src/b/c.go"},
		"src/":         {"src/a.go"},
		"src/**":       {"src/a.go", "src/b/c.go"},
		"**/*.go":      {"a.go", "x/a.go", "x/y/a.go"},
		"internal/*/x": {"internal/a/x", "internal/a/x/y"},
		"go.mod":       {"go.mod"},
		"./go.mod":     {"go.mod"},
		"a/**/b/c.txt": {"a/b/c.txt", "a/q/r/b/c.txt"},
	}
	no := map[string][]string{
		"*.go":         {"x/a.go", "a.rs"},
		"src":          {"srcx/a.go", "other/src/a.go"},
		"src/**":       {"docs/a.go"},
		"internal/*/x": {"internal/x", "internal/a/b/x"},
		"go.mod":       {"sub/go.mod", "go.sum"},
		"a/**/b/c.txt": {"a/b/d.txt"},
	}
	for pat, ps := range yes {
		for _, p := range ps {
			if !Match(pat, p) {
				t.Errorf("Match(%q, %q) = false", pat, p)
			}
		}
	}
	for pat, ps := range no {
		for _, p := range ps {
			if Match(pat, p) {
				t.Errorf("Match(%q, %q) = true", pat, p)
			}
		}
	}
}

// repo makes a git repository with committed files and returns its directory.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	for p, c := range files {
		write(t, dir, p, c)
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func write(t *testing.T, dir, p, c string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
		t.Fatal(err)
	}
}

func keyOf(t *testing.T, dir string, globs ...string) string {
	t.Helper()
	files, _, err := Gather(context.Background(), dir, globs)
	if err != nil {
		t.Fatal(err)
	}
	return Key(Inputs{Name: "n", Argv: []string{"x"}, Project: "p", Globs: globs, Files: files})
}

func TestGatherKeyFollowsTheTree(t *testing.T) {
	dir := repo(t, map[string]string{"a.go": "package a", "docs/readme.md": "hi", "b/b.go": "package b"})
	clean := keyOf(t, dir)
	if keyOf(t, dir) != clean {
		t.Fatal("clean tree: key not stable")
	}
	cloneDir := t.TempDir()
	runGit(t, cloneDir, "clone", "-q", dir, cloneDir+"/c")
	if got := keyOf(t, cloneDir+"/c"); got != clean {
		t.Error("a fresh clone of the same commit must have the same key (nothing machine-specific in it)")
	}

	// A dirty tracked file hashes its content: different from clean, and different per content.
	write(t, dir, "a.go", "package a // edited")
	dirty1 := keyOf(t, dir)
	if dirty1 == clean {
		t.Fatal("dirty tracked file did not change the key")
	}
	write(t, dir, "a.go", "package a // edited again")
	if keyOf(t, dir) == dirty1 {
		t.Fatal("a second edit of the dirty file did not change the key")
	}
	write(t, dir, "a.go", "package a")
	if keyOf(t, dir) != clean {
		t.Fatal("restoring the content must restore the key")
	}

	// Untracked, not ignored: part of the key under the default glob.
	write(t, dir, "gen/out.go", "x")
	if keyOf(t, dir) == clean {
		t.Fatal("an untracked file under the default glob did not change the key")
	}
	untracked := keyOf(t, dir)
	write(t, dir, "gen/out.go", "y")
	if keyOf(t, dir) == untracked {
		t.Fatal("an untracked file's content did not change the key")
	}
	os.Remove(filepath.Join(dir, "gen/out.go"))
	os.Remove(filepath.Join(dir, "gen"))

	// Deleted tracked file.
	os.Remove(filepath.Join(dir, "b/b.go"))
	if keyOf(t, dir) == clean {
		t.Fatal("a deleted tracked file did not change the key")
	}
	runGit(t, dir, "checkout", "--", "b/b.go")

	// A staged-only change: the index has the new content, the work tree equals it.
	write(t, dir, "a.go", "package a // staged")
	runGit(t, dir, "add", "a.go")
	if keyOf(t, dir) == clean {
		t.Fatal("a staged change did not change the key")
	}
}

func TestGatherGlobsScopeTheKey(t *testing.T) {
	dir := repo(t, map[string]string{"src/a.go": "a", "docs/r.md": "r"})
	srcKey := keyOf(t, dir, "src/**")
	write(t, dir, "docs/r.md", "changed")
	if keyOf(t, dir, "src/**") != srcKey {
		t.Error("a change outside the glob changed the key")
	}
	write(t, dir, "docs/new.md", "new")
	if keyOf(t, dir, "src/**") != srcKey {
		t.Error("an untracked file outside the glob changed the key")
	}
	write(t, dir, "src/a.go", "b")
	if keyOf(t, dir, "src/**") == srcKey {
		t.Error("a change inside the glob did not change the key")
	}
	if keyOf(t, dir, "src/**") == keyOf(t, dir, "docs/**") {
		t.Error("different globs, same key")
	}
}

func TestGatherIgnoredFilesAreNotInTheKey(t *testing.T) {
	dir := repo(t, map[string]string{"a.go": "a", ".gitignore": "out/\n"})
	k := keyOf(t, dir)
	write(t, dir, "out/x.bin", "1")
	if keyOf(t, dir) != k {
		t.Error("an ignored file changed the key")
	}
}

func TestGatherOutsideRepoFails(t *testing.T) {
	if _, _, err := Gather(context.Background(), t.TempDir(), nil); err == nil {
		t.Fatal("no repository: Gather must fail so the step just runs")
	}
}
