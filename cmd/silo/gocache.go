package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"

	"github.com/your-moon/silo/internal/buildcache"
)

func cmdGoCacheProg(args []string) error {
	fs := flag.NewFlagSet("gocacheprog", flag.ExitOnError)
	defDir := os.Getenv("SILO_GO_CACHE_DIR")
	if defDir == "" {
		if g := os.Getenv("GOCACHE"); g != "" && g != "off" {
			defDir = filepath.Join(g, "silo-prog")
		} else {
			defDir = filepath.Join(os.TempDir(), "silo-gocache")
		}
	}
	dir := fs.String("dir", defDir, "local L1 cache directory (default $SILO_GO_CACHE_DIR, else $GOCACHE/silo-prog or temp dir)")
	server := fs.String("server", os.Getenv("SILO_URL"), "pool server URL (default $SILO_URL; empty: local-only L1 cache)")
	readOnly := fs.Bool("read-only", envTrue("SILO_GO_CACHE_READONLY"), "fetch from the pool server without uploading new entries (or SILO_GO_CACHE_READONLY=1)")
	fs.Parse(args)
	return buildcache.RunGoCacheProg(context.Background(), buildcache.GoCacheProgOpts{
		Dir:      *dir,
		Server:   *server,
		Token:    os.Getenv("CI_JOB_TOKEN"),
		ReadOnly: *readOnly,
	}, os.Stdin, os.Stdout)
}

func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
