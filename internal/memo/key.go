// Package memo skips a CI step whose exact inputs already passed.
//
// `silo memo -- CMD` computes a key from everything the step is declared to read,
// asks the pool server whether a job of the same project already ran CMD to
// success on that key, and runs CMD only when it did not. Every failure of the
// lookup (server down, slow, GitLab down, no token) means "run CMD": the memo
// can make CI faster, never wrong because it was unreachable.
package memo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// FileID is one file that is part of a key: its repo-relative path and what its content is.
// A clean tracked file is its git object id ("g:<oid>"), no file is read. A file the work tree changed
// and an untracked file are hashed by content ("c:<sha256>"); a deleted tracked file is "deleted".
type FileID struct {
	Path string
	ID   string
}

// KV is a name and a value: an env var and its value ("unset" never equals an empty value), or an image
// and its local digest.
type KV struct{ Name, Value string }

// Inputs is everything a key is made of.
type Inputs struct {
	Name    string   // the step's name
	Argv    []string // the command
	Project string   // CI_PROJECT_PATH
	Globs   []string // the --key-files patterns, as given
	Files   []FileID
	Env     []KV
	Images  []KV
	Outputs []string // the --out paths; a step without them keeps the key it had before they existed
}

// Key is the sha256 (hex) of the inputs. Every field is length-prefixed, so no two different inputs
// share a byte stream; Files, Env, Images and Outputs are sorted first, so their order never matters.
func Key(in Inputs) string {
	h := sha256.New()
	w := func(parts ...string) {
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s", len(p), p)
		}
		h.Write([]byte{'\n'})
	}
	w("silo-memo-v1")
	w("name", in.Name)
	w(append([]string{"argv"}, in.Argv...)...)
	w("project", in.Project)
	w(append([]string{"globs"}, in.Globs...)...)
	files := append([]FileID(nil), in.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	for _, f := range files {
		w("file", f.Path, f.ID)
	}
	for _, kind := range []struct {
		tag string
		kvs []KV
	}{{"env", in.Env}, {"image", in.Images}} {
		kvs := append([]KV(nil), kind.kvs...)
		sort.Slice(kvs, func(i, j int) bool { return kvs[i].Name < kvs[j].Name })
		for _, kv := range kvs {
			w(kind.tag, kv.Name, kv.Value)
		}
	}
	if len(in.Outputs) > 0 { // never an empty line: it would change every key already on record
		outs := append([]string(nil), in.Outputs...)
		sort.Strings(outs)
		w(append([]string{"outputs"}, outs...)...)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Match reports whether a slash-separated repo-relative path is selected by pattern. `**` matches any number
// of path segments (also none), the other segments are path.Match patterns, and a pattern that names a
// directory (`src`, `src/`) selects everything below it.
func Match(pattern, p string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	pattern = strings.TrimSuffix(pattern, "/")
	if pattern == "" || pattern == "." {
		return true
	}
	return matchSegs(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

// matchSegs matches the pattern's segments against the path's segments; once the pattern is used up the
// path may have more segments (the pattern named a directory).
func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			if len(rest) == 0 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegs(rest, segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], segs[0]); err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return true
}

func matchAny(globs []string, p string) bool {
	if len(globs) == 0 {
		return true // the default: the whole tree
	}
	for _, g := range globs {
		if Match(g, p) {
			return true
		}
	}
	return false
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.quotepath=off"}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Gather lists the files of the repository that contains dir which the globs select (all of them when
// there are none), each with its identity, and the repository's top directory.
//
// Tracked and clean: the object id from the index, no file is read. Tracked and changed in the work tree
// (git ls-files -m), and untracked and not ignored: hashed by content, so a dirty tree never reuses the
// key of a clean one. Gitignored files are not part of the key: name what a step reads from there in
// --key-env or keep it out of the ignore list.
func Gather(ctx context.Context, dir string, globs []string) (files []FileID, top string, err error) {
	b, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, "", err
	}
	top = strings.TrimSpace(string(b))
	files, err = GatherTop(ctx, top, globs)
	return files, top, err
}

// GatherTop is Gather for a repository whose top directory is already known. The three git calls run at
// the same time, so the slowest one (`ls-files -m`, which re-hashes files git cannot prove unchanged by
// their timestamps) is the whole wait instead of the sum. Splitting `-m` over several processes was
// measured and does not help: each process takes as long as the whole.
func GatherTop(ctx context.Context, top string, globs []string) ([]FileID, error) {
	type out struct {
		b   []byte
		err error
	}
	run := func(args ...string) <-chan out {
		c := make(chan out, 1)
		go func() { b, err := git(ctx, top, args...); c <- out{b, err} }()
		return c
	}
	stagedC := run("ls-files", "-s", "-z")
	changedC := run("ls-files", "-m", "-z")
	untrackedC := run("ls-files", "-o", "--exclude-standard", "-z")
	st, ch, un := <-stagedC, <-changedC, <-untrackedC // all three, so no goroutine outlives the call
	for _, r := range []out{st, ch, un} {
		if r.err != nil {
			return nil, r.err
		}
	}
	staged, changed, untracked := st.b, ch.b, un.b
	dirty := map[string]bool{}
	for _, p := range splitZ(changed) {
		dirty[p] = true
	}
	var files []FileID
	var err error
	for _, rec := range splitZ(staged) {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			return nil, fmt.Errorf("git ls-files -s: unexpected line %q", rec)
		}
		f := strings.Fields(meta) // mode oid stage
		if len(f) != 3 || !matchAny(globs, p) {
			continue
		}
		id := "g:" + f[0] + ":" + f[1] + ":" + f[2]
		if dirty[p] && f[0] != "160000" { // a submodule's own changes are not this repo's content
			if id, err = contentID(filepath.Join(top, filepath.FromSlash(p))); err != nil {
				return nil, err
			}
		}
		files = append(files, FileID{p, id})
	}
	for _, p := range splitZ(untracked) {
		if !matchAny(globs, p) {
			continue
		}
		id, err := contentID(filepath.Join(top, filepath.FromSlash(p)))
		if err != nil {
			return nil, err
		}
		files = append(files, FileID{p, id})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Path != files[j].Path {
			return files[i].Path < files[j].Path
		}
		return files[i].ID < files[j].ID
	})
	return files, nil
}

// CITop is the repository top of the job without asking git: $CI_PROJECT_DIR, when the working directory
// dir lies inside it and no other repository (a .git on the way) sits between them, and prefix is dir
// relative to it ("" at the top). ok is false whenever that cannot be told for certain, and the caller asks
// git instead; a wrong top would key another repository's files, so a doubt is never resolved by guessing.
func CITop(dir, ciDir string) (top, prefix string, ok bool) {
	if ciDir == "" {
		return "", "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", false
	}
	abs, err1 := filepath.EvalSymlinks(abs)
	root, err2 := filepath.EvalSymlinks(ciDir)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", false
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return "", "", false
	}
	for d := abs; d != root; d = filepath.Dir(d) { // a nested repository: its own top is the answer
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return "", "", false
		}
	}
	if rel == "." {
		rel = ""
	} else {
		rel = filepath.ToSlash(rel) + "/"
	}
	return root, rel, true
}

func splitZ(b []byte) []string {
	var out []string
	for _, s := range strings.Split(string(b), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// contentID hashes a file by what it holds (a symlink by its target, never followed). A file that is gone
// is "deleted".
func contentID(p string) (string, error) {
	fi, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return "deleted", nil
	}
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "mode:%o\n", fi.Mode().Perm()&0o100) // only the executable bit is part of a git file's mode
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "link:%s", t)
	case fi.IsDir():
		return "dir", nil // a nested repository or an empty directory: its files are not this repo's
	default:
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	}
	return "c:" + hex.EncodeToString(h.Sum(nil)), nil
}
