// Package db keeps migrated throwaway databases warm for CI jobs.
//
// A migrated database is a cache: regenerable, keyed by the migrations that made it. `silo db lease` computes
// that key in the job, asks the host's engine daemon for a copy of the template with that key
// (CREATE DATABASE ... TEMPLATE, milliseconds) and, when there is none, runs the job's own migrate command
// once against an empty database that then becomes the template. Everything that touches Postgres goes
// through the Engine interface, so the decisions (key, naming, dedupe of concurrent builds, TTL, eviction)
// are plain code with a fake engine under test.
package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/your-moon/silo/internal/memo"
)

// KeyInputs is everything a template's identity is made of.
type KeyInputs struct {
	Engine  string // "postgres"
	ImageID string // the engine image's content digest: another Postgres is another database
	Migrate string // the migrate command as written
	Files   []memo.FileID
}

// Key is the sha256 (hex) of the inputs. Fields are length-prefixed, so no two different inputs share a
// byte stream, and files are sorted, so their order never matters.
func Key(in KeyInputs) string {
	h := sha256.New()
	w := func(parts ...string) {
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s", len(p), p)
		}
		h.Write([]byte{'\n'})
	}
	w("silo-db-v1")
	w("engine", in.Engine)
	w("image", in.ImageID)
	w("migrate", in.Migrate)
	files := append([]memo.FileID(nil), in.Files...)
	sort.Slice(files, func(i, j int) bool {
		if files[i].Path != files[j].Path {
			return files[i].Path < files[j].Path
		}
		return files[i].ID < files[j].ID
	})
	for _, f := range files {
		w("file", f.Path, f.ID)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Database names. Only these are ever created or dropped by silo db; anything else in the engine is left alone.
const (
	prefixTemplate = "tpl_"
	prefixLease    = "lease_"
	prefixBuild    = "bld_"
	prefixSpare    = "spare_" // a lease made ahead of time: renamed to a lease name when one is asked for
)

var reOurs = regexp.MustCompile(`^(tpl_[0-9a-f]{12}|lease_[0-9a-f]{12}_[0-9]{1,3}|spare_[0-9a-f]{12}_[0-9]{1,3}|bld_[0-9a-f]{12}_[0-9a-f]{6})$`)

// Ours reports whether name is a database silo db made.
func Ours(name string) bool { return reOurs.MatchString(name) }

// Key12 is the part of a key that names things.
func Key12(key string) string {
	if len(key) < 12 {
		return key
	}
	return key[:12]
}

// TemplateName is the database that holds the migrated state of a key.
func TemplateName(key string) string { return prefixTemplate + Key12(key) }

// LeaseName is slot n of a key. It is the same name for every job that takes slot n: the DSN of a lease
// depends on the key and the slot only, never on a random name, so a test binary that reads DATABASE_URL
// sees the same value in every run of the same migrations and Go's test cache can reuse its results.
func LeaseName(key string, n int) string { return fmt.Sprintf("%s%s_%d", prefixLease, Key12(key), n) }

// SpareName is the ready copy n of a key's template.
func SpareName(key string, n int) string { return fmt.Sprintf("%s%s_%d", prefixSpare, Key12(key), n) }

// FullKey is a template's identity: the key the client computed from the migrations, bound to the engine's
// image by the daemon, which knows its own image. The client never asks for the digest.
func FullKey(clientKey, imageID string) string {
	h := sha256.New()
	fmt.Fprintf(h, "silo-db-key-v2\n%d:%s%d:%s", len(imageID), imageID, len(clientKey), clientKey)
	return hex.EncodeToString(h.Sum(nil))
}

// BuildName is the scratch database of one build.
func BuildName(key, rnd string) string { return prefixBuild + Key12(key) + "_" + rnd }

// KeyOf is the 12-hex part of one of our database names.
func KeyOf(name string) string {
	if !Ours(name) {
		return ""
	}
	_, rest, _ := strings.Cut(name, "_")
	return rest[:12]
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// GatherFiles lists the files that make up a template key: everything under migrations plus the --key-files
// patterns, all relative to dir (the job's working directory), each as its git object id, or its content
// hash when the work tree changed it (memo.Gather rules). $CI_PROJECT_DIR spares git the question where the
// repository's top is; without it one `git rev-parse` answers top and prefix together.
func GatherFiles(ctx context.Context, dir, migrations string, keyFiles []string) ([]memo.FileID, error) {
	top, prefix, ok := memo.CITop(dir, os.Getenv("CI_PROJECT_DIR"))
	if !ok {
		out, err := git(ctx, dir, "rev-parse", "--show-toplevel", "--show-prefix")
		if err != nil {
			return nil, fmt.Errorf("the key needs a git work tree: %w", err)
		}
		lines := strings.Split(out, "\n")
		if len(lines) < 1 || lines[0] == "" {
			return nil, fmt.Errorf("the key needs a git work tree")
		}
		top = lines[0]
		if len(lines) > 1 {
			prefix = lines[1]
		}
	}
	globs := []string{}
	for _, g := range append([]string{migrations}, keyFiles...) {
		g = strings.TrimPrefix(path.Clean(path.Join(prefix, g)), "./")
		if g == ".." || strings.HasPrefix(g, "../") {
			return nil, fmt.Errorf("%q is outside the repository", g)
		}
		globs = append(globs, g)
	}
	files, err := memo.GatherTop(ctx, top, globs)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no files under %s: the key would not depend on the migrations", migrations)
	}
	return files, nil
}
