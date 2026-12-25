package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/buildcache"
	"github.com/your-moon/silo/internal/memo"
)

// The build cache and the memo records live with the server the jobs talk to. A second server that only shows pages
// (CacheStatsFrom) asks that one for the numbers; the records themselves never leave it.

const (
	cacheStatsEvery   = 30 * time.Second
	cacheStatsTimeout = 2 * time.Second
	maxCacheStats     = 4 << 20
)

// cacheStats is the answer of /api/v1/cache-stats.
type cacheStats struct {
	BuildCache []buildcache.ProtoStats `json:"build_cache"`
	Memo       []memo.Stats            `json:"memo"`

	BuildCacheProjects []buildcache.ProjectStats `json:"build_cache_projects,omitempty"` // BuildCache per project
}

// ownCacheStats are the numbers of this server itself.
func (s *Server) ownCacheStats() cacheStats {
	out := cacheStats{BuildCache: s.buildCacheStats(), Memo: s.Memo.Store.AllStats()}
	if s.BuildCache != nil {
		out.BuildCacheProjects = s.BuildCache.Store.ProjectStats()
	}
	return out
}

// apiCacheStats gives this server's own numbers and never those of CacheStatsFrom, so two servers that name each other
// do not hand the same ones back and forth. Like /api/v1/hosts and /metrics it knows no ui_projects: the server that
// shows them applies its own.
func (s *Server) apiCacheStats(w http.ResponseWriter, r *http.Request) {
	out := s.ownCacheStats()
	if out.BuildCache == nil {
		out.BuildCache = []buildcache.ProtoStats{}
	}
	if out.Memo == nil {
		out.Memo = []memo.Stats{}
	}
	writeUI(w, out)
}

// shownCacheStats is what the pages show: this server's own numbers, and those of CacheStatsFrom where it has none.
func (s *Server) shownCacheStats() cacheStats {
	out := s.ownCacheStats()
	if up := s.upstream.Load(); up != nil {
		if s.BuildCache == nil {
			out.BuildCache, out.BuildCacheProjects = up.BuildCache, up.BuildCacheProjects
		}
		if len(out.Memo) == 0 {
			out.Memo = up.Memo
		}
	}
	return out
}

// pollCacheStats asks CacheStatsFrom until ctx ends. While it does not answer the last numbers stay.
func (s *Server) pollCacheStats(ctx context.Context) {
	failing := false
	for {
		err := s.pullCacheStats(ctx)
		if err != nil && !failing && ctx.Err() == nil { // once per outage, not every round
			logger.Warn("cache_stats_upstream_unavailable", "request_id", "none", "error", err)
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(cacheStatsEvery):
		}
	}
}

func (s *Server) pullCacheStats(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, cacheStatsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.CacheStatsFrom, "/")+"/api/v1/cache-stats", nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "silo")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %d", resp.StatusCode)
	}
	var got cacheStats
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxCacheStats)).Decode(&got); err != nil {
		return fmt.Errorf("the answer could not be read: %w", err)
	}
	if old := s.upstream.Load(); old == nil || !reflect.DeepEqual(*old, got) {
		s.upstream.Store(&got)
		s.upstreamRev.Add(1) // after the store: a page built in between is built once more, never kept too long
	}
	return nil
}

var logger = newLogger()

// newLogger writes one JSON object per line (constant message, values in fields, never a token), as the memo one does.
func newLogger() *slog.Logger {
	env := os.Getenv("SILO_ENV")
	if env == "" {
		env = "unknown"
	}
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "@timestamp"
		case slog.MessageKey:
			a.Key = "message"
		}
		return a
	}})
	return slog.New(h).With("service", "silo", "env", env, "logger", "pool")
}
