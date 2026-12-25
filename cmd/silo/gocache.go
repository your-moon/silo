package main

import (
	"context"
	"flag"
	"io"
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
	stats := fs.Bool("stats", envTrue("SILO_GO_CACHE_STATS"), "log one line with the hits, misses and uploads to stderr at the end (or SILO_GO_CACHE_STATS=1)")
	fs.Parse(args)
	opts := buildcache.GoCacheProgOpts{
		Dir:      *dir,
		Server:   *server,
		Token:    os.Getenv("CI_JOB_TOKEN"),
		ReadOnly: *readOnly,
	}
	if *stats {
		opts.OnClose = func(st buildcache.GoCacheProgStats) { logGoCacheStats(os.Stderr, st) }
	}
	return buildcache.RunGoCacheProg(context.Background(), opts, os.Stdin, os.Stdout)
}

// logGoCacheStats writes the totals of one go command: the sentence to read in a job's log, and the numbers as
// fields for whoever collects it.
func logGoCacheStats(w io.Writer, st buildcache.GoCacheProgStats) {
	jobLogger(w, "gocacheprog").Info("gocacheprog_stats", "summary", st.String(),
		"local_hits", st.L1Hits, "remote_hits", st.L2Hits, "misses", st.Misses,
		"uploaded", st.Uploaded, "dropped", st.Dropped, "bytes_up", st.BytesUp, "bytes_down", st.BytesDown)
}

func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
