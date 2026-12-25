package memo

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/your-moon/silo/internal/units"
)

const (
	// DefaultMaxOut is the size cap of a step's outputs when --max-out-size is not given.
	DefaultMaxOut = 256 << 20
	// MaxArtifact is the largest artifact the server stores (Store.MaxArtifact), so also the most a client packs.
	MaxArtifact = 512 << 20
)

// ErrTooLarge says that outputs or an artifact are over the size cap.
var ErrTooLarge = errors.New("over the size limit")

func tooLarge(limit int64) error { return fmt.Errorf("%w of %s", ErrTooLarge, units.Human(limit)) }

// CleanOutputs normalizes --out paths: relative to the repository top, cleaned, sorted, without duplicates and
// without a path that lies below another one. A path that is the top itself, leaves it or touches a .git is refused.
func CleanOutputs(paths []string) ([]string, error) {
	all := make([]string, 0, len(paths))
	for _, p := range paths {
		if err := checkPath(p); err != nil {
			return nil, err
		}
		all = append(all, path.Clean(p))
	}
	sort.Strings(all)
	var out []string
	for _, p := range all {
		if !slices.ContainsFunc(out, func(o string) bool { return within(o, p) }) {
			out = append(out, p)
		}
	}
	return out, nil
}

// checkPath accepts a relative path below the top. Any ".." is refused, also one that Clean would resolve, and so
// is any .git in any case: a restored .git/config or hook is code that the next git command runs.
func checkPath(p string) error {
	switch {
	case path.Clean(p) == ".":
		return fmt.Errorf("output path %q: must name something below the repository top", p)
	case path.IsAbs(p) || strings.ContainsRune(p, 0):
		return fmt.Errorf("output path %q: must be relative to the repository top", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("output path %q: must not contain ..", p)
		}
		if isGit(seg) {
			return fmt.Errorf("output path %q: .git is never an output", p)
		}
	}
	return nil
}

func isGit(seg string) bool { return strings.EqualFold(seg, ".git") }

// within reports whether p is dir or below it (both clean).
func within(dir, p string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// checkLink accepts a symlink whose target stays in the repository. A ".." is only allowed at the start: the link's
// own directory is a real one, so leading ".." climb real directories, while one after a name could climb out of
// wherever another symlink leads. What the target's names lead to on disk is checked by checkLinkOnDisk.
func checkLink(name, target string) error {
	bad := fmt.Errorf("symlink %q -> %q: leaves the repository", name, target)
	if target == "" || path.IsAbs(target) || strings.ContainsRune(target, 0) {
		return bad
	}
	named := false
	for _, seg := range strings.Split(target, "/") {
		switch {
		case seg == "" || seg == ".":
		case seg == "..":
			if named {
				return bad
			}
		case isGit(seg):
			return fmt.Errorf("symlink %q -> %q: points into .git", name, target)
		default:
			named = true
		}
	}
	if to := path.Join(path.Dir(name), target); to == ".." || strings.HasPrefix(to, "../") {
		return bad
	}
	return nil
}

// checkLinkOnDisk follows the link through whatever is on disk, other symlinks included; os.Root refuses to leave
// the top. A dangling link is fine.
func checkLinkOnDisk(rt *os.Root, name string) error {
	if _, err := rt.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("symlink %q: %w", name, err)
	}
	return nil
}

// checkParents refuses an output that is reached through a symlink or a file.
func checkParents(rt *os.Root, p string) error {
	for i, c := range p {
		if c != '/' {
			continue
		}
		fi, err := rt.Lstat(p[:i])
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("output path %q: %q is not a directory", p, p[:i])
		}
	}
	return nil
}

// capWriter fails with ErrTooLarge instead of writing more than limit bytes.
type capWriter struct {
	w        io.Writer
	n, limit int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.limit-c.n {
		return 0, tooLarge(c.limit)
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// capReader fails with ErrTooLarge once more than limit bytes were read.
type capReader struct {
	r        io.Reader
	n, limit int64
}

func (c *capReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.n += int64(n); c.n > c.limit {
		return 0, tooLarge(c.limit)
	}
	return n, err
}

// PackOutputs writes the outputs below root to a temporary tar.gz (the caller removes it) and returns its path,
// sha256 and size. The same tree always gives the same bytes: sorted paths, no times and no owners. maxBytes caps
// the tar and the compressed file each. A path that does not exist is an error: the step did not make what it
// was declared to make.
func PackOutputs(root string, relPaths []string, maxBytes int64) (tmpFile string, sha256Hex string, size int64, err error) {
	fail := func(err error) (string, string, int64, error) { return "", "", 0, err }
	outs, err := CleanOutputs(relPaths)
	if err != nil {
		return fail(err)
	}
	if len(outs) == 0 {
		return fail(errors.New("no output paths"))
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return fail(err)
	}
	defer rt.Close()
	var names []string
	for _, o := range outs {
		if err := checkParents(rt, o); err != nil {
			return fail(err)
		}
		if _, err := rt.Lstat(o); errors.Is(err, fs.ErrNotExist) {
			return fail(fmt.Errorf("output %q does not exist after the command", o))
		}
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(o)), func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			names = append(names, filepath.ToSlash(rel))
			return checkPath(filepath.ToSlash(rel))
		})
		if err != nil {
			return fail(err)
		}
	}
	sort.Strings(names) // a directory still comes before what is in it

	tmp, err := os.CreateTemp("", "silo-memo-*.tar.gz")
	if err != nil {
		return fail(err)
	}
	defer func() {
		if cerr := tmp.Close(); err == nil && cerr != nil {
			tmpFile, sha256Hex, size, err = fail(cerr)
		}
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	packed := &capWriter{w: io.MultiWriter(tmp, h), limit: maxBytes}
	buf := bufio.NewWriterSize(packed, 64<<10)
	gz, err := gzip.NewWriterLevel(buf, gzip.BestSpeed)
	if err != nil {
		return fail(err)
	}
	tw := tar.NewWriter(&capWriter{w: gz, limit: maxBytes})
	for _, n := range names {
		if err := packOne(rt, tw, n); err != nil {
			return fail(fmt.Errorf("pack %s: %w", n, err))
		}
	}
	for _, end := range []func() error{tw.Close, gz.Close, buf.Flush} {
		if err := end(); err != nil {
			return fail(err)
		}
	}
	return tmp.Name(), hex.EncodeToString(h.Sum(nil)), packed.n, nil
}

func packOne(rt *os.Root, tw *tar.Writer, name string) error {
	fi, err := rt.Lstat(name)
	if err != nil {
		return err
	}
	hdr := &tar.Header{Name: name, Mode: int64(fi.Mode().Perm())} // no time, no owner
	switch {
	case fi.IsDir():
		hdr.Typeflag, hdr.Name = tar.TypeDir, name+"/"
	case fi.Mode()&fs.ModeSymlink != 0:
		hdr.Typeflag, hdr.Mode = tar.TypeSymlink, 0o777 // a link's own mode differs between systems and means nothing
		if hdr.Linkname, err = rt.Readlink(name); err != nil {
			return err
		}
		if err := checkLink(name, hdr.Linkname); err != nil {
			return err
		}
		if err := checkLinkOnDisk(rt, name); err != nil {
			return err
		}
	case fi.Mode().IsRegular():
		hdr.Typeflag, hdr.Size = tar.TypeReg, fi.Size()
	default:
		return fmt.Errorf("neither a file, a directory nor a symlink (%s)", fi.Mode().Type())
	}
	if hdr.Typeflag != tar.TypeReg {
		return tw.WriteHeader(hdr)
	}
	f, err := rt.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	n, err := io.Copy(tw, f)
	if err == nil && n != hdr.Size {
		err = errors.New("the file changed while it was packed")
	}
	return err
}

// UnpackOutputs replaces the outputs below root with those of the archive r. It is all or nothing: the archive is
// first downloaded in full and compared with expectedSHA256, then unpacked into a private directory next to the
// outputs with every entry checked, and only then renamed into place; an error on the way puts the old outputs back.
func UnpackOutputs(root string, relPaths []string, r io.Reader, expectedSHA256 string, maxBytes int64) error {
	outs, err := CleanOutputs(relPaths)
	if err != nil {
		return err
	}
	if len(outs) == 0 {
		return errors.New("no output paths")
	}
	tmp, err := os.CreateTemp("", "silo-memo-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), &capReader{r: r, limit: maxBytes}); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != expectedSHA256 {
		return fmt.Errorf("the artifact's sha256 is %s, the record says %s", got, expectedSHA256)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}

	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rt.Close()
	for _, o := range outs {
		if err := checkParents(rt, o); err != nil {
			return err
		}
	}
	// In the repository, so that a rename never crosses a file system; it ignores itself, so a job killed right
	// here does not change the key of the next step.
	stageDir, err := os.MkdirTemp(root, ".silo-memo-")
	if err != nil {
		return err
	}
	stage := filepath.Base(stageDir)
	defer removeTree(stageDir)
	if err := rt.WriteFile(stage+"/.gitignore", []byte("*\n"), 0o644); err != nil {
		return err
	}
	u := &unpacker{rt: rt, stage: stage, outs: outs, kinds: map[string]byte{}, limit: maxBytes}
	if err := u.extract(bufio.NewReaderSize(tmp, 64<<10)); err != nil {
		return err
	}
	if err := u.swap(); err != nil {
		u.rollback()
		return err
	}
	return nil
}

type dirMode struct {
	name string
	mode fs.FileMode
}

type unpacker struct {
	rt    *os.Root
	stage string // the private directory, relative to the top
	outs  []string
	limit int64

	kinds map[string]byte // every entry so far: its path and type
	total int64           // file bytes the headers announced
	dirs  []dirMode
	links []string

	undo []func() // what puts the tree back, run last to first
}

// check validates one entry before anything is written for it and returns its clean path and the index of the
// output it belongs to.
func (u *unpacker) check(hdr *tar.Header) (name string, out int, err error) {
	name = hdr.Name
	if hdr.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	if err := checkPath(name); err != nil {
		return "", 0, err
	}
	if path.Clean(name) != name {
		return "", 0, fmt.Errorf("archive entry %q: not a clean path", hdr.Name)
	}
	out = slices.IndexFunc(u.outs, func(o string) bool { return within(o, name) })
	if out < 0 {
		return "", 0, fmt.Errorf("archive entry %q: outside the declared outputs", hdr.Name)
	}
	if _, dup := u.kinds[name]; dup {
		return "", 0, fmt.Errorf("archive entry %q: twice in the archive", hdr.Name)
	}
	// Everything below an output lies in a directory the archive made itself: never behind a symlink.
	if name != u.outs[out] && u.kinds[path.Dir(name)] != tar.TypeDir {
		return "", 0, fmt.Errorf("archive entry %q: its parent is not a directory of the archive", hdr.Name)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
	case tar.TypeReg:
		// The announced size counts, not only the bytes read: a sparse file is far larger than its data.
		if hdr.Size < 0 || hdr.Size > u.limit-u.total {
			return "", 0, tooLarge(u.limit)
		}
		u.total += hdr.Size
	case tar.TypeSymlink:
		if err := checkLink(name, hdr.Linkname); err != nil {
			return "", 0, err
		}
	default:
		return "", 0, fmt.Errorf("archive entry %q: type %q is not allowed", hdr.Name, hdr.Typeflag)
	}
	u.kinds[name] = hdr.Typeflag
	return name, out, nil
}

func (u *unpacker) staged(out int) string { return fmt.Sprintf("%s/new%d", u.stage, out) }

// extract unpacks into the private directory. Nothing is ever opened that already exists, so names that are
// different here but the same on a case-insensitive file system fail instead of following each other.
func (u *unpacker) extract(r io.Reader) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(&capReader{r: gz, limit: u.limit})
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, out, err := u.check(hdr)
		if err != nil {
			return err
		}
		to := u.staged(out) + strings.TrimPrefix(name, u.outs[out])
		mode := fs.FileMode(hdr.Mode) & 0o777
		switch hdr.Typeflag {
		case tar.TypeDir:
			u.dirs = append(u.dirs, dirMode{name, mode}) // set at the end: a read-only directory could not be filled
			err = u.rt.Mkdir(to, 0o700)
		case tar.TypeSymlink:
			u.links = append(u.links, name)
			err = u.rt.Symlink(hdr.Linkname, to)
		default:
			err = u.writeFile(to, mode, tr)
		}
		if err != nil {
			return err
		}
	}
	for _, o := range u.outs {
		if _, ok := u.kinds[o]; !ok {
			return fmt.Errorf("the artifact does not have the output %q", o)
		}
	}
	return nil
}

func (u *unpacker) writeFile(to string, mode fs.FileMode, r io.Reader) error {
	f, err := u.rt.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// swap moves the old outputs out of the way and the new ones in, then checks where the symlinks lead and sets
// the directories' modes.
func (u *unpacker) swap() error {
	for i, o := range u.outs {
		if err := u.mkParents(o); err != nil {
			return err
		}
		switch fi, err := u.rt.Lstat(o); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		default:
			if err := u.move(o, fmt.Sprintf("%s/old%d", u.stage, i), fi); err != nil {
				return err
			}
		}
		if err := u.rt.Rename(u.staged(i), o); err != nil {
			return err
		}
		u.undo = append(u.undo, func() {
			if fi, err := u.rt.Lstat(o); err == nil && fi.IsDir() {
				_ = u.rt.Chmod(o, 0o700) // its mode may already be a read-only one
			}
			_ = u.rt.Rename(o, u.staged(i))
		})
	}
	for _, l := range u.links {
		if err := checkLinkOnDisk(u.rt, l); err != nil {
			return err
		}
	}
	for _, d := range slices.Backward(u.dirs) { // children first
		if err := u.rt.Chmod(d.name, d.mode); err != nil {
			return err
		}
	}
	return nil
}

// move renames an old output into the private directory. A directory without write permission cannot change its
// parent, so it gets one for the move; undo restores it.
func (u *unpacker) move(from, to string, fi fs.FileInfo) error {
	if fi.IsDir() && fi.Mode().Perm()&0o200 == 0 {
		if err := u.rt.Chmod(from, fi.Mode().Perm()|0o700); err != nil {
			return err
		}
		u.undo = append(u.undo, func() { _ = u.rt.Chmod(from, fi.Mode().Perm()) })
	}
	if err := u.rt.Rename(from, to); err != nil {
		return err
	}
	u.undo = append(u.undo, func() { _ = u.rt.Rename(to, from) })
	return nil
}

// mkParents makes the directories above an output that are not there.
func (u *unpacker) mkParents(p string) error {
	for i, c := range p {
		if c != '/' {
			continue
		}
		dir := p[:i]
		switch err := u.rt.Mkdir(dir, 0o755); {
		case err == nil:
			u.undo = append(u.undo, func() { _ = u.rt.Remove(dir) })
		case !errors.Is(err, fs.ErrExist):
			return err
		}
	}
	return nil
}

func (u *unpacker) rollback() {
	for _, f := range slices.Backward(u.undo) {
		f()
	}
}

// removeTree is RemoveAll that also gets rid of read-only directories.
func removeTree(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) // before WalkDir reads it
		}
		return nil
	})
	os.RemoveAll(dir)
}
