package memo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

const mib = 1 << 20

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// tree is everything below dir: path -> mode, type and content. Times are left out.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		fi, err := d.Info()
		if err != nil || rel == "." {
			return err
		}
		if rel == ".git" {
			return fs.SkipDir
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			out[rel] = "link " + l
		case fi.IsDir():
			out[rel] = fi.Mode().String()
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fi.Mode().String() + " " + string(b)
		}
		return nil
	}))
	return out
}

func wantTree(t *testing.T, what, dir string, want map[string]string) {
	t.Helper()
	if got := tree(t, dir); !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", what, got, want)
	}
}

func pack(t *testing.T, root string, outs ...string) ([]byte, string) {
	t.Helper()
	f, sum, size, err := PackOutputs(root, outs, mib)
	must(t, err)
	defer os.Remove(f)
	b, err := os.ReadFile(f)
	must(t, err)
	if sum != sha(b) || size != int64(len(b)) {
		t.Fatalf("PackOutputs says %s, %d bytes; the file is %s, %d bytes", sum, size, sha(b), len(b))
	}
	return b, sum
}

// buildTree makes outputs with everything that has to survive: modes, an empty and a read-only directory, symlinks,
// a long and a non-ASCII name.
func buildTree(t *testing.T) string {
	root := t.TempDir()
	write(t, root, "web/dist/index.html", "<html>")
	write(t, root, "web/dist/bin/tool", "#!/bin/sh\n")
	must(t, os.Chmod(filepath.Join(root, "web/dist/bin/tool"), 0o755))
	write(t, root, "web/dist/ro/file", "read only")
	must(t, os.Chmod(filepath.Join(root, "web/dist/ro/file"), 0o444))
	must(t, os.MkdirAll(filepath.Join(root, "web/dist/empty"), 0o750))
	write(t, root, "web/dist/"+strings.Repeat("long/", 40)+"ünï.js", "deep")
	must(t, os.Symlink("bin/tool", filepath.Join(root, "web/dist/tool")))
	must(t, os.Symlink("../../../src", filepath.Join(root, "web/dist/bin/src")))
	must(t, os.Symlink("gone", filepath.Join(root, "web/dist/dangling")))
	write(t, root, "gen/api.go", "package gen")
	write(t, root, "src/a.ts", "source")
	must(t, os.Chmod(filepath.Join(root, "web/dist/ro"), 0o555))
	t.Cleanup(func() { os.Chmod(filepath.Join(root, "web/dist/ro"), 0o755) })
	return root
}

func TestPackIsDeterministic(t *testing.T) {
	t.Parallel()
	a, b := buildTree(t), buildTree(t)
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	must(t, os.Chtimes(filepath.Join(b, "web/dist/index.html"), old, old))
	ab, _ := pack(t, a, "web/dist", "gen/api.go")
	bb, _ := pack(t, b, "./gen/api.go", "web/dist/", "web/dist/bin", "web/dist") // other order, spelling, repeats
	if !bytes.Equal(ab, bb) {
		t.Fatal("the same tree gave two archives")
	}
	gz, err := gzip.NewReader(bytes.NewReader(ab))
	must(t, err)
	var names []string
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		names = append(names, strings.TrimSuffix(h.Name, "/"))
		if h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" || h.ModTime.Unix() != 0 || h.Mode&^0o777 != 0 {
			t.Errorf("%s carries something of this machine: %+v", h.Name, h)
		}
	}
	if !sort.StringsAreSorted(names) || len(names) < 10 {
		t.Errorf("entries not sorted: %v", names)
	}
}

func TestPackUnpackRoundTrip(t *testing.T) {
	t.Parallel()
	src := buildTree(t)
	b, sum := pack(t, src, "web/dist", "gen/api.go")
	want := tree(t, src)
	dst := t.TempDir()
	write(t, dst, "src/a.ts", "source")
	write(t, dst, "web/dist/stale.js", "from an older build") // an old output that must go
	must(t, os.Chmod(filepath.Join(dst, "web/dist"), 0o555))  // and cannot even be renamed as it is
	must(t, UnpackOutputs(dst, []string{"gen/api.go", "web/dist"}, bytes.NewReader(b), sum, mib))
	t.Cleanup(func() { os.Chmod(filepath.Join(dst, "web/dist/ro"), 0o755) })
	wantTree(t, "restored", dst, want)
	// and again over itself, read-only directory included
	must(t, UnpackOutputs(dst, []string{"gen/api.go", "web/dist"}, bytes.NewReader(b), sum, mib))
	wantTree(t, "restored twice", dst, want)
}

func TestPackStripsSetuid(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, root, "out", "x")
	must(t, os.Chmod(filepath.Join(root, "out"), 0o755|fs.ModeSetuid))
	b, sum := pack(t, root, "out")
	must(t, UnpackOutputs(root, []string{"out"}, bytes.NewReader(b), sum, mib))
	fi, err := os.Stat(filepath.Join(root, "out"))
	must(t, err)
	if fi.Mode() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestCleanOutputs(t *testing.T) {
	got, err := CleanOutputs([]string{"./web/dist/", "gen", "web//dist", "gen/api.go", "gen.go"})
	if want := []string{"gen", "gen.go", "web/dist"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("CleanOutputs = %v, %v, want %v", got, err, want)
	}
	for _, p := range []string{"", ".", "./", "..", "../x", "a/../../x", "a/../b", "/etc", "a/..", ".git", ".git/hooks", "./.GIT/config", "sub/.git", "a\x00b"} {
		if _, err := CleanOutputs([]string{"ok", p}); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestPackRefuses(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	noise := make([]byte, 100_000)
	rand.New(rand.NewSource(1)).Read(noise)
	cases := map[string]struct {
		make func(root, outside string)
		max  int64
		want string
	}{
		"missing":               {func(string, string) {}, mib, "does not exist"},
		"nested .git":           {func(r, _ string) { write(t, r, "out/dep/.git/config", "x") }, mib, ".git"},
		"absolute symlink":      {func(r, o string) { write(t, r, "out/a", ""); os.Symlink(o, r+"/out/l") }, mib, "leaves the repository"},
		"escaping symlink":      {func(r, _ string) { write(t, r, "out/a", ""); os.Symlink("../../x", r+"/out/l") }, mib, "leaves the repository"},
		"symlink into .git":     {func(r, _ string) { write(t, r, "out/a", ""); os.Symlink("../.git/config", r+"/out/l") }, mib, ".git"},
		"output is a bad link":  {func(r, _ string) { os.Symlink("../x", r+"/out") }, mib, "leaves the repository"},
		"symlink via a symlink": {func(r, o string) { write(t, r, "out/a", ""); os.Symlink(o, r+"/ext"); os.Symlink("../ext", r+"/out/l") }, mib, "escapes"},
		"fifo":                  {func(r, _ string) { write(t, r, "out/a", ""); syscall.Mkfifo(r+"/out/p", 0o644) }, mib, "neither a file"},
		"too large unpacked":    {func(r, _ string) { write(t, r, "out/zeros", strings.Repeat("\x00", 100_000)) }, 50_000, "over the size limit"},
		"too large packed":      {func(r, _ string) { write(t, r, "out/noise", string(noise)) }, 50_000, "over the size limit"},
		"too many empty files": {func(r, _ string) {
			for i := range 20 {
				write(t, r, "out/"+strings.Repeat("x", i+1), "")
			}
		}, 5_000, "over the size limit"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			c.make(root, outside)
			f, sum, size, err := PackOutputs(root, []string{"out"}, c.max)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want one with %q", err, c.want)
			}
			if f != "" || sum != "" || size != 0 {
				t.Errorf("an error came with a result: %q %q %d", f, sum, size)
			}
		})
	}
	t.Run("parent is a symlink", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		write(t, outside, "secret", "s")
		must(t, os.Symlink(outside, root+"/web"))
		if _, _, _, err := PackOutputs(root, []string{"web/secret"}, mib); err == nil {
			t.Error("packed a file outside the repository")
		}
	})
	if _, _, _, err := PackOutputs(t.TempDir(), nil, mib); err == nil {
		t.Error("no paths: want an error")
	}
	if left, _ := filepath.Glob(tmp + "/silo-memo-*"); len(left) != 0 {
		t.Errorf("temporary archives left behind: %v", left)
	}
}

// targz builds an archive by hand, so it can hold what PackOutputs never writes.
func targz(t *testing.T, entries ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = "evil"
			h.Size = int64(len(body))
		}
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		must(t, tw.WriteHeader(&h))
		io.WriteString(tw, body)
	}
	must(t, tw.Close())
	must(t, gz.Close())
	return buf.Bytes()
}

func dirE(n string) tar.Header  { return tar.Header{Name: n, Typeflag: tar.TypeDir} }
func fileE(n string) tar.Header { return tar.Header{Name: n, Typeflag: tar.TypeReg} }
func linkE(n, to string) tar.Header {
	return tar.Header{Name: n, Linkname: to, Typeflag: tar.TypeSymlink}
}

func TestUnpackRefusesHostileArchives(t *testing.T) {
	t.Parallel()
	cases := map[string][]tar.Header{
		"dot dot":                    {dirE("out"), fileE("../pwned")},
		"dot dot below an output":    {dirE("out"), fileE("out/../../pwned")},
		"dot dot that stays inside":  {dirE("out"), dirE("out/a"), fileE("out/a/../b")},
		"absolute":                   {dirE("out"), fileE("/tmp/silo-pwned")},
		"not declared":               {dirE("out"), fileE("src/a.go")},
		"prefix of a declared name":  {dirE("out"), fileE("output")},
		"parent of an output":        {dirE("."), dirE("out")},
		".git":                       {dirE("out"), fileE(".git/hooks/pre-commit")},
		".git inside the output":     {dirE("out"), dirE("out/.git"), fileE("out/.git/config")},
		"unclean name":               {dirE("out"), fileE("out//a")},
		"dot in the name":            {dirE("out"), fileE("out/./a")},
		"twice":                      {dirE("out"), fileE("out/a"), fileE("out/a")},
		"no parent":                  {dirE("out"), fileE("out/a/b")},
		"below a file":               {fileE("out"), fileE("out/a")},
		"output missing":             {},
		"absolute symlink":           {dirE("out"), linkE("out/l", "/etc")},
		"escaping symlink":           {dirE("out"), linkE("out/l", "../../outside")},
		"output itself a bad link":   {linkE("out", "../outside")},
		"empty symlink":              {dirE("out"), linkE("out/l", "")},
		"symlink into .git":          {dirE("out"), linkE("out/l", "../.git/hooks")},
		"write through a symlink":    {dirE("out"), linkE("out/l", "../src"), fileE("out/l/a.go")},
		"write through the output":   {linkE("out", "src"), fileE("out/a.go")},
		"symlink replaced by a file": {dirE("out"), linkE("out/l", "../src/a.go"), fileE("out/l")},
		// every link stays inside when read as text, together they lead out
		"climb behind a symlink": {dirE("out"), dirE("out/a"), dirE("out/a/b"), linkE("out/a/b/top", "../../.."), linkE("out/l", "a/b/top/../outside")},
		// the checkout has ext -> outside
		"through the checkout's symlink": {dirE("out"), linkE("out/l", "../ext/secret")},
		"dangling through it":            {dirE("out"), linkE("out/l", "../ext/nothing")},
		"symlink loop":                   {dirE("out"), linkE("out/l", "l")},
		"hard link":                      {dirE("out"), {Name: "out/h", Linkname: "src/a.go", Typeflag: tar.TypeLink}},
		"fifo":                           {dirE("out"), {Name: "out/p", Typeflag: tar.TypeFifo}},
		"device":                         {dirE("out"), {Name: "out/d", Typeflag: tar.TypeChar}},
	}
	cases["behind a symlink to its own directory"] = []tar.Header{dirE("out"), dirE("out/b"), linkE("out/l", "b"), fileE("out/l/x")}
	why := map[string]string{ // where a later check would refuse it too
		"not declared":              "outside the declared outputs",
		"prefix of a declared name": "outside the declared outputs",
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			write(t, base, "outside/secret", "s")
			write(t, root, "src/a.go", "source")
			write(t, root, "out/old", "old build")
			must(t, os.Symlink(filepath.Join(base, "outside"), filepath.Join(root, "ext")))
			must(t, os.Chmod(filepath.Join(root, "out"), 0o555))
			t.Cleanup(func() { os.Chmod(filepath.Join(root, "out"), 0o755) })
			before := tree(t, base)
			b := targz(t, entries...)
			if err := UnpackOutputs(root, []string{"out"}, bytes.NewReader(b), sha(b), mib); err == nil || !strings.Contains(err.Error(), why[name]) {
				t.Errorf("err = %v, want one with %q", err, why[name])
			}
			wantTree(t, "after a refused archive", base, before)
		})
	}
}

func TestUnpackRefusesASymlinkedParent(t *testing.T) {
	t.Parallel()
	b := targz(t, dirE("web/dist"), fileE("web/dist/a"))
	for _, target := range []string{t.TempDir(), "src"} { // out of the repository, and inside it
		root := t.TempDir()
		write(t, root, "src/keep", "x")
		must(t, os.Symlink(target, filepath.Join(root, "web")))
		before := tree(t, root)
		if err := UnpackOutputs(root, []string{"web/dist"}, bytes.NewReader(b), sha(b), mib); err == nil {
			t.Errorf("wrote through web -> %s", target)
		}
		wantTree(t, "after the refusal", root, before)
	}
}

func TestUnpackRefusesABadDownload(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	write(t, src, "out/a", "new")
	good, sum := pack(t, src, "out")
	flipped := bytes.Clone(good)
	flipped[len(flipped)/2] ^= 1
	var bomb []byte
	{
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		must(t, tw.WriteHeader(&tar.Header{Name: "out", Typeflag: tar.TypeReg, Size: 5 * mib, Mode: 0o644}))
		tw.Write(make([]byte, 5*mib))
		tw.Close()
		gz.Close()
		bomb = buf.Bytes()
	}
	headers := []tar.Header{dirE("out")} // no content at all, but every entry takes 512 bytes
	for i := range 20 {
		headers = append(headers, dirE("out/"+strings.Repeat("x", i+1)))
	}
	many := targz(t, headers...)
	notGzip := []byte("<html>proxy error</html>")
	cases := map[string]struct {
		body io.Reader
		sum  string
		max  int64
	}{
		"truncated":        {bytes.NewReader(good[:len(good)-5]), sum, mib},
		"empty":            {strings.NewReader(""), sum, mib},
		"corrupt":          {bytes.NewReader(flipped), sum, mib},
		"no sha":           {bytes.NewReader(good), "", mib},
		"connection lost":  {io.MultiReader(bytes.NewReader(good[:10]), errReader{}), sum, mib},
		"over the cap":     {bytes.NewReader(good), sum, int64(len(good)) - 1},
		"gzip bomb":        {bytes.NewReader(bomb), sha(bomb), mib},
		"many entries":     {bytes.NewReader(many), sha(many), 5000},
		"not an archive":   {bytes.NewReader(notGzip), sha(notGzip), mib},
		"short but hashed": {bytes.NewReader(good[:len(good)-20]), sha(good[:len(good)-20]), mib},
	}
	for name, c := range cases {
		dst := t.TempDir()
		write(t, dst, "out/a", "old")
		before := tree(t, dst)
		if err := UnpackOutputs(dst, []string{"out"}, c.body, c.sum, c.max); err == nil {
			t.Errorf("%s: accepted", name)
		}
		wantTree(t, name, dst, before)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("reset by peer") }

// A sparse file announces far more than the archive has bytes for.
func TestUnpackCountsAnnouncedSizes(t *testing.T) {
	u := &unpacker{outs: []string{"out"}, kinds: map[string]byte{}, limit: mib}
	if _, _, err := u.check(&tar.Header{Name: "out", Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.check(&tar.Header{Name: "out/a", Typeflag: tar.TypeReg, Size: mib}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{1, 1 << 62, -1} {
		if _, _, err := u.check(&tar.Header{Name: "out/b", Typeflag: tar.TypeReg, Size: size}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("size %d on top of the cap: %v", size, err)
		}
	}
}

// --- server ---

func artifactReq(t *testing.T, e *env, method, key, token, sum string, body io.Reader) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+"/api/v1/memo/"+key+"/artifact", body)
	req.Header.Set("JOB-TOKEN", token)
	if sum != "" {
		req.Header.Set(ArtifactHeader, sum)
	}
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	must(t, err)
	return resp.StatusCode, b
}

func outRec(b []byte) map[string]any {
	r := rec()
	r["artifact_sha256"], r["artifact_size"] = sha(b), len(b)
	return r
}

// storeOutputs uploads content and records it, as a client does.
func storeOutputs(t *testing.T, e *env, key, token, content string) {
	t.Helper()
	b := []byte(content)
	if code, msg := artifactReq(t, e, "PUT", key, token, sha(b), bytes.NewReader(b)); code != 201 {
		t.Fatalf("PUT: %d %s", code, msg)
	}
	if code, msg := e.do(t, "POST", key, token, outRec(b)); code != 201 {
		t.Fatalf("POST: %d %s", code, msg)
	}
}

func branchJobs() map[string]fakeJob {
	j := func(ref, source string) fakeJob {
		return fakeJob{ProjectID: 10, Path: "grp/app", Status: "running", Ref: ref, Default: "main", Source: source}
	}
	return map[string]fakeJob{"main": j("main", "push"), "main2": j("main", "push"), "main3": j("main", "push"),
		"feat": j("feat/x", "push"), "feat2": j("feat/x", "push"), "mr": j("main", "merge_request_event"), "tB": jobB}
}

func TestArtifactRoundTripAndProjectIsolation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA, "tA2": jobA, "tB": jobB})
	b := []byte("outputs")
	if code, _ := artifactReq(t, e, "PUT", k1, "tA", sha(b), bytes.NewReader(b)); code != 201 {
		t.Fatalf("PUT: %d", code)
	}
	if code, _ := artifactReq(t, e, "GET", k1, "tA", "", nil); code != 404 {
		t.Errorf("an artifact without a record was served: %d", code)
	}
	if code, _ := e.do(t, "POST", k1, "tA", outRec(b)); code != 201 {
		t.Fatal("POST")
	}
	if _, body := e.do(t, "GET", k1, "tA2", nil); !strings.Contains(body, sha(b)) {
		t.Errorf("the record does not name its artifact: %s", body)
	}
	if code, got := artifactReq(t, e, "GET", k1, "tA2", sha(b), nil); code != 200 || !bytes.Equal(got, b) {
		t.Errorf("GET: %d %q", code, got)
	}
	if code, _ := artifactReq(t, e, "GET", k1, "tA2", k2, nil); code != 404 {
		t.Errorf("another sha256 than the record's was asked for: %d", code)
	}
	for _, tok := range []string{"tB", "nonsense", ""} {
		if code, _ := artifactReq(t, e, "GET", k1, tok, "", nil); code != 404 {
			t.Errorf("token %q read the artifact: %d", tok, code)
		}
	}
	// a claim is enough for a lookup, never for the content
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/memo/"+k1+"/artifact", nil)
	req.Header.Set("JOB-TOKEN", "unknown")
	req.Header.Set(ClaimHeader, "10")
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("an unverified claim read the artifact: %d", resp.StatusCode)
	}
}

func TestArtifactPutRefuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	e.svc.Store.MaxArtifact = 10
	small, big := []byte("0123456789"), []byte("0123456789a")
	unsized := func(b []byte) io.Reader { return io.MultiReader(bytes.NewReader(b)) } // no Content-Length
	for name, c := range map[string]struct {
		key, token, sum string
		body            io.Reader
		want            int
	}{
		"bad key":             {"short", "tA", sha(small), bytes.NewReader(small), 400},
		"no sha256":           {k1, "tA", "", bytes.NewReader(small), 400},
		"another sha256":      {k1, "tA", k2, bytes.NewReader(small), 400},
		"no token":            {k1, "", sha(small), bytes.NewReader(small), 401},
		"bad token":           {k1, "x", sha(small), bytes.NewReader(small), 401},
		"too large":           {k1, "tA", sha(big), bytes.NewReader(big), 413},
		"too large, unsized":  {k1, "tA", sha(big), unsized(big), 413},
		"exactly at the size": {k1, "tA", sha(small), unsized(small), 201},
	} {
		if code, msg := artifactReq(t, e, "PUT", c.key, c.token, c.sum, c.body); code != c.want {
			t.Errorf("%s: %d %s, want %d", name, code, msg, c.want)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(e.svc.Store.ProjectDir("p10"), "artifacts"))
	if len(entries) != 1 || entries[0].Name() != k1+".tar.gz" {
		t.Errorf("artifacts directory: %v", entries)
	}
}

func TestRecordNeedsItsArtifact(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	if code, _ := e.do(t, "POST", k1, "tA", outRec([]byte("never sent"))); code != 409 {
		t.Errorf("a record of outputs that are not there: %d, want 409", code)
	}
	storeOutputs(t, e, k1, "tA", "one")
	if code, _ := e.do(t, "POST", k1, "tA", outRec([]byte("another size"))); code != 409 {
		t.Errorf("a record of other outputs than are there: %d, want 409", code)
	}
	bad := outRec([]byte("one"))
	bad["artifact_sha256"] = "../x"
	if code, _ := e.do(t, "POST", k1, "tA", bad); code != 400 {
		t.Errorf("bad sha256: %d, want 400", code)
	}
}

func TestBranchCannotPoisonTheDefaultBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, branchJobs())
	get := func(tok string) string {
		code, b := artifactReq(t, e, "GET", k1, tok, "", nil)
		if code != 200 {
			return ""
		}
		return string(b)
	}
	storeOutputs(t, e, k1, "feat", "from the branch")
	if got := get("main"); got != "" {
		t.Errorf("main read the branch's outputs %q", got)
	}
	if code, _ := e.do(t, "GET", k1, "main", nil); code != 404 {
		t.Errorf("main hit the branch's record: %d", code)
	}
	if got := get("feat2"); got != "from the branch" {
		t.Errorf("the branch's next job got %q", got)
	}
	if got := get("mr"); got != "from the branch" { // merge requests and branches share one namespace
		t.Errorf("the merge request got %q", got)
	}
	storeOutputs(t, e, k1, "main", "from main")
	storeOutputs(t, e, k1, "mr", "from the merge request")
	if got := get("main"); got != "from main" {
		t.Errorf("main got %q", got)
	}
	// a branch reads through to main
	storeOutputs(t, e, k2, "main", "only on main")
	if code, b := artifactReq(t, e, "GET", k2, "feat", "", nil); code != 200 || string(b) != "only on main" {
		t.Errorf("read-through: %d %q", code, b)
	}
	if code, _ := e.do(t, "GET", k2, "feat", nil); code != 200 {
		t.Errorf("read-through of the record: %d", code)
	}
	// both have k1: the job gets the bytes its record names
	if code, b := artifactReq(t, e, "GET", k1, "feat", sha([]byte("from main")), nil); code != 200 || string(b) != "from main" {
		t.Errorf("by sha256: %d %q", code, b)
	}
	// a plain record goes to the project's one namespace from any branch: it must not replace main's outputs
	if code, _ := e.do(t, "POST", k1, "feat", rec()); code != 409 {
		t.Errorf("a branch's plain record over main's outputs: %d, want 409", code)
	}
	if got := get("main"); got != "from main" {
		t.Errorf("main got %q after that", got)
	}
}

// The lookup that does not wait for GitLab must not hand a branch's record to a default-branch job.
func TestUnverifiedLookupKeepsBranchesApart(t *testing.T) {
	t.Parallel()
	e := newEnv(t, branchJobs())
	storeOutputs(t, e, k1, "feat", "from the branch")
	for tok, want := range map[string]int{"main2": 404, "feat2": 200, "tB": 404, "nonsense": 404} { // none seen before
		if code, _ := e.doClaim(t, k1, tok, "10"); code != want {
			t.Errorf("%s: %d, want %d", tok, code, want)
		}
	}
	e.svc.V.Wait()
	storeOutputs(t, e, k1, "main", "from main")
	slowGitLab(e, 700*time.Millisecond)
	start := time.Now()
	if code, _ := e.doClaim(t, k1, "main3", "10"); code != 200 {
		t.Errorf("main's own record: %d", code)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("a record of the default branch waited %v for GitLab", took)
	}
	e.svc.V.Wait()
}

func TestBranchLookupsCountForOneProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, branchJobs())
	storeOutputs(t, e, k1, "feat", "x")
	e.do(t, "GET", k1, "feat", nil) // hit in the branch namespace
	e.do(t, "GET", k1, "main", nil) // miss
	st := e.svc.Store.AllStats()
	if len(st) != 1 || st[0].Label != "grp/app" || st[0].Hits != 1 || st[0].Misses != 1 {
		t.Errorf("stats = %+v, want one project with 1 hit and 1 miss", st)
	}
}

// A step without outputs keeps one namespace for all branches.
func TestPlainRecordsAreSharedAcrossBranches(t *testing.T) {
	t.Parallel()
	e := newEnv(t, branchJobs())
	if code, _ := e.do(t, "POST", k1, "feat", rec()); code != 201 {
		t.Fatal("POST")
	}
	if code, body := e.do(t, "GET", k1, "main", nil); code != 200 || strings.Contains(body, "artifact") {
		t.Errorf("main: %d %s", code, body)
	}
}

func TestPruneArtifacts(t *testing.T) {
	t.Parallel()
	s, now := newStore(t)
	put := func(key string, recorded bool) {
		t.Helper()
		b := []byte("x" + key)
		must(t, s.PutArtifact("p1", key, bytes.NewReader(b), int64(len(b)), sha(b)))
		if recorded {
			must(t, s.Put("p1", key, Record{ArtifactSHA256: sha(b), ArtifactSize: int64(len(b))}))
		}
	}
	has := func(key string) bool {
		f, _, err := s.OpenArtifact("p1", key)
		if err == nil {
			f.Close()
		}
		return err == nil
	}
	put(key(1), true)
	*now = now.Add(Retention - time.Hour)
	put(key(2), true)
	put(key(3), false) // its record never came
	stale := filepath.Join(s.ProjectDir("p1"), "artifacts", ".tmp-1")
	must(t, os.WriteFile(stale, nil, 0o600))
	must(t, os.Chtimes(stale, *now, *now))
	*now = now.Add(2 * time.Hour) // key 1 is past the retention
	put(key(4), false)            // its record is on the way
	must(t, s.Put("p1", key(5), Record{}))
	if has(key(1)) || has(key(3)) || !has(key(2)) || !has(key(4)) {
		t.Errorf("after the prune: expired %v, orphan %v (want false); live %v, being recorded %v (want true)", has(key(1)), has(key(3)), has(key(2)), has(key(4)))
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("an abandoned upload stayed")
	}
	// over the record cap the artifact goes with its record
	s.Max = 1
	*now = now.Add(2 * time.Hour)
	must(t, s.Put("p1", key(6), Record{}))
	if has(key(2)) {
		t.Error("the artifact of a dropped record stayed")
	}
}

// --- client and server ---

// build is a step whose command makes dist/ (ignored by git) with the given content.
func build(t *testing.T, e *env) (s *step, content *string, run func(...func(*Options)) (int, string)) {
	s = newStep(t, e)
	write(t, s.dir, ".gitignore", "dist/\n")
	content = new(string)
	*content = "build 1"
	return s, content, func(mods ...func(*Options)) (int, string) {
		return s.run(append([]func(*Options){func(o *Options) {
			o.Outputs = []string{"./dist/"}
			o.Exec = func(context.Context, []string, io.Reader, io.Writer, io.Writer) int {
				s.runs.Add(1)
				write(t, s.dir, "dist/app.js", *content)
				return s.exit
			}
		}}, mods...)...)
	}
}

func dist(t *testing.T, s *step) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(s.dir, "dist/app.js"))
	return string(b)
}

func artifacts(t *testing.T, e *env, ns string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(e.svc.Store.ProjectDir(ns), "artifacts", "*"))
	must(t, err)
	return m
}

func TestRunRestoresOutputs(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s, content, run := build(t, e)
	if code, _ := run(); code != 0 || s.err.Len() != 0 {
		t.Fatalf("first run: %d %q", code, s.err)
	}
	*content = "build 2" // what a second run would make: it must not run
	must(t, os.RemoveAll(filepath.Join(s.dir, "dist")))
	write(t, s.dir, "dist/stale.js", "older build")
	code, out := run()
	s.wantRan(1, "same inputs")
	if code != 0 || dist(t, s) != "build 1" {
		t.Errorf("hit: %d, dist/app.js = %q (stderr %q)", code, dist(t, s), s.err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "dist/stale.js")); err == nil {
		t.Error("a file that is not of this build stayed in the output")
	}
	if !strings.HasPrefix(out, "silo memo: unit passed for these exact inputs on ci-1 at 2026-12-06 12:00 UTC (job 77, 0s, restored ") || !strings.HasSuffix(out, " B); skipped\n") {
		t.Errorf("hit message %q", out)
	}
	// without --out it is another step
	s.run()
	s.wantRan(2, "the same command without --out")

	s.vars["SILO_MEMO"] = "refresh"
	run()
	s.wantRan(3, "refresh")
	s.vars["SILO_MEMO"] = ""
	must(t, os.RemoveAll(filepath.Join(s.dir, "dist")))
	run()
	s.wantRan(3, "after the refresh")
	if dist(t, s) != "build 2" {
		t.Errorf("the refresh did not replace the outputs: %q", dist(t, s))
	}
}

func TestRunFailsOpenWhenOutputsCannotBeRestored(t *testing.T) {
	t.Parallel()
	for name, breakIt := range map[string]func(t *testing.T, file string){
		"corrupt":   func(t *testing.T, f string) { must(t, os.WriteFile(f, []byte("garbage"), 0o644)) },
		"truncated": func(t *testing.T, f string) { must(t, os.Truncate(f, 20)) },
		"missing":   func(t *testing.T, f string) { must(t, os.Remove(f)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, map[string]fakeJob{"tA": jobA})
			s, content, run := build(t, e)
			run()
			breakIt(t, artifacts(t, e, "p10")[0])
			*content = "build 2"
			if code, _ := run(); code != 0 {
				t.Errorf("exit %d", code)
			}
			s.wantRan(2, "the artifact is broken")
			if dist(t, s) != "build 2" || !strings.Contains(s.err.String(), "could not be restored") {
				t.Errorf("dist %q, stderr %q", dist(t, s), s.err)
			}
			run() // and that run repaired the artifact
			s.wantRan(2, "after the repair")
			// the command's own exit code counts on this path too
			breakIt(t, artifacts(t, e, "p10")[0])
			s.exit = 5
			if code, _ := run(); code != 5 {
				t.Errorf("a failing command after a broken artifact: exit %d, want 5", code)
			}
		})
	}
}

func TestRunNeverStoresTheOutputsOfAFailure(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s, _, run := build(t, e)
	s.exit = 3
	if code, _ := run(); code != 3 {
		t.Errorf("exit %d", code)
	}
	if a, n := artifacts(t, e, "p10"), count(t, e.svc.Store, "p10"); len(a) != 0 || n != 0 {
		t.Errorf("artifacts %v and %d records after a failure", a, n)
	}
}

func TestRunKeepsThePassWhenOutputsCannotBeStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s, content, run := build(t, e)
	*content = strings.Repeat("x", 5000)
	// a server of an older version: it knows records, not artifacts
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/artifact") {
			http.NotFound(w, r)
			return
		}
		e.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer old.Close()
	for name, mod := range map[string]func(*Options){
		"output not made":  func(o *Options) { o.Outputs = append(o.Outputs, "gen") },
		"output too large": func(o *Options) { o.MaxOutSize = 1000 },
		"upload refused":   func(o *Options) { o.Server = old.URL },
	} {
		if code, _ := run(mod); code != 0 {
			t.Errorf("%s: exit %d, but the command passed", name, code)
		}
		if !strings.Contains(s.err.String(), "outputs not stored, so not recorded: ") {
			t.Errorf("%s: stderr %q", name, s.err)
		}
	}
	s.wantRan(3, "none of them was a hit")
	if n := count(t, e.svc.Store, "p10"); n != 0 {
		t.Errorf("%d records without their outputs", n)
	}
}

func TestRunRefusesABadOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s, _, run := build(t, e)
	bad := func(o *Options) { o.Outputs = []string{"../elsewhere"} }
	if code, _ := run(bad); code != 2 || !strings.Contains(s.err.String(), "--out") {
		t.Errorf("exit %d, stderr %q", code, s.err)
	}
	s.wantRan(0, "a wrong command line")
	s.vars["SILO_MEMO"] = "off"
	run(bad)
	s.wantRan(1, "off always runs the command")
}

func TestRunOutputsOnABranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, branchJobs())
	s, content, run := build(t, e)
	s.vars["CI_JOB_TOKEN"] = "feat"
	*content = "branch"
	run()
	s.vars["CI_JOB_TOKEN"] = "main" // the same inputs on main: it builds for itself
	*content = "main"
	run()
	s.wantRan(2, "main after the branch")
	for tok, want := range map[string]string{"main2": "main", "feat2": "", "mr": ""} {
		must(t, os.RemoveAll(filepath.Join(s.dir, "dist")))
		s.vars["CI_JOB_TOKEN"] = tok
		run()
		s.wantRan(2, tok)
		if got := dist(t, s); (want != "" && got != want) || got == "" { // a branch may get either
			t.Errorf("%s restored %q", tok, got)
		}
	}
}

// The real command, from a directory below the top: --out is relative to the top, like --key-files.
func TestRunRealCommandFromASubdirectory(t *testing.T) {
	t.Parallel()
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	s, _, _ := build(t, e)
	write(t, s.dir, "web/x.ts", "x")
	run := func() {
		t.Helper()
		if code, _ := s.run(func(o *Options) {
			o.Dir = filepath.Join(s.dir, "web")
			o.Outputs, o.Exec = []string{"dist"}, nil
			o.Argv = []string{"sh", "-c", "cd '" + s.dir + "' && mkdir dist && echo $$ > dist/app.js"} // mkdir fails if it is there
		}); code != 0 {
			t.Fatalf("exit %d: %s", code, s.err)
		}
	}
	run()
	first := dist(t, s)
	must(t, os.RemoveAll(filepath.Join(s.dir, "dist")))
	run()
	if got := dist(t, s); got != first || got == "" || !strings.Contains(s.out.String(), "skipped") {
		t.Errorf("restored %q, want %q; stdout %q", got, first, s.out)
	}
}
