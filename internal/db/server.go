package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Server is the daemon of one host: the Manager behind a unix socket. Whoever can connect to the socket may
// lease, release and sweep; nothing here gives a client more than the engine's own databases.
type Server struct {
	M   *Manager
	Log io.Writer
}

func (s *Server) logf(format string, a ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, time.Now().UTC().Format(time.RFC3339)+" "+format+"\n", a...)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code, c := http.StatusInternalServerError, ""
	switch {
	case errors.Is(err, ErrLeaseLimit):
		code, c = http.StatusTooManyRequests, "lease_limit"
	case errors.Is(err, ErrUnknownBuild):
		code, c = http.StatusNotFound, "unknown_build"
	case errors.Is(err, context.Canceled):
		code = 499
	}
	writeJSON(w, code, ErrorWire{Error: err.Error(), Code: c})
}

func (s *Server) engine(ctx context.Context) (EngineWire, error) {
	info, err := s.M.Eng.Ensure(ctx)
	if err != nil {
		return EngineWire{}, err
	}
	return EngineWire{Image: info.Image, ImageID: info.ImageID, Port: info.Port, Password: info.Password, Bind: info.Bind}, nil
}

// Handler serves /v1.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/engine", func(w http.ResponseWriter, r *http.Request) {
		e, err := s.engine(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, e)
	})
	mux.HandleFunc("POST /v1/lease", func(w http.ResponseWriter, r *http.Request) {
		var in LeaseWire
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSON(w, 400, ErrorWire{Error: "bad body: " + err.Error()})
			return
		}
		if len(in.Key) < 12 {
			writeJSON(w, 400, ErrorWire{Error: "key is too short"})
			return
		}
		eng, err := s.engine(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		req := in.request()
		req.Key = FullKey(in.Key, eng.ImageID) // the daemon knows its own image: the client never asks for it
		res, err := s.M.Lease(r.Context(), req)
		if err != nil {
			s.logf("lease %s project=%s: %v", Key12(req.Key), in.Project, err)
			fail(w, err)
			return
		}
		s.logf("lease %s project=%s hit=%v spare=%v build_ticket=%v copy_ms=%d waited_ms=%d", Key12(req.Key), in.Project, res.Hit, res.Spare, res.Ticket != nil, res.CopyMS, res.WaitedMS)
		writeJSON(w, 200, ResultWire{res, eng})
	})
	mux.HandleFunc("POST /v1/build/{id}/finish", func(w http.ResponseWriter, r *http.Request) {
		var in FinishWire
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSON(w, 400, ErrorWire{Error: "bad body: " + err.Error()})
			return
		}
		eng, err := s.engine(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		res, err := s.M.FinishBuild(r.Context(), r.PathValue("id"), in.OK, in.BuildMS)
		if err != nil {
			s.logf("finish build %s ok=%v: %v", r.PathValue("id"), in.OK, err)
			fail(w, err)
			return
		}
		s.logf("finish build %s ok=%v build_ms=%d", r.PathValue("id"), in.OK, in.BuildMS)
		writeJSON(w, 200, ResultWire{res, eng})
	})
	mux.HandleFunc("POST /v1/release", func(w http.ResponseWriter, r *http.Request) {
		var in ReleaseWire
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSON(w, 400, ErrorWire{Error: "bad body: " + err.Error()})
			return
		}
		n, err := s.M.Release(r.Context(), in.Names, in.Holder)
		s.logf("release names=%v holder=%s dropped=%d err=%v", in.Names, in.Holder, n, err)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, map[string]int{"released": n})
	})
	mux.HandleFunc("POST /v1/sweep", func(w http.ResponseWriter, r *http.Request) {
		rep, err := s.M.Sweep(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, rep)
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		var ev []Event
		if fs, ok := s.M.Sink.(*FileSink); ok {
			ev = fs.Events()
		}
		writeJSON(w, 200, s.M.Status(r.Context(), ev))
	})
	return mux
}

// Listen opens the unix socket: mode 0660 and, when group is set, owned by that group (the daemon's user must
// be a member of it). A stale socket file of a dead daemon is replaced; a live one is an error.
func Listen(path, group string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("another silo db serve already listens on %s", path)
	}
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		l.Close()
		return nil, err
	}
	if group != "" {
		g, err := user.LookupGroup(group)
		if err != nil {
			l.Close()
			return nil, fmt.Errorf("group %s: %w", group, err)
		}
		gid, _ := strconv.Atoi(g.Gid)
		if err := os.Chown(path, -1, gid); err != nil {
			l.Close()
			return nil, fmt.Errorf("chgrp %s %s: %w (the daemon's user must be in that group)", group, path, err)
		}
	}
	return l, nil
}

// Serve runs the daemon on l until ctx ends: it recovers the engine's state, sweeps every sweepEvery, and
// serves requests.
func (s *Server) Serve(ctx context.Context, l net.Listener, sweepEvery time.Duration) error {
	if _, err := s.engine(ctx); err != nil {
		return fmt.Errorf("starting the engine: %w", err)
	}
	if gone, err := s.M.Recover(ctx); err != nil {
		s.logf("recover: %v", err)
	} else if len(gone) > 0 {
		s.logf("recover: dropped %s", strings.Join(gone, ", "))
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		t := time.NewTicker(sweepEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				rep, err := s.M.Sweep(ctx)
				if err != nil {
					s.logf("sweep: %v", err)
				}
				if n := len(rep.ExpiredLeases) + len(rep.EvictedTemplate) + len(rep.ExpiredBuilds) + len(rep.Orphans) + len(rep.DroppedSpares); n > 0 {
					s.logf("sweep: leases %v templates %v builds %v orphans %v spares %v", rep.ExpiredLeases, rep.EvictedTemplate, rep.ExpiredBuilds, rep.Orphans, rep.DroppedSpares)
				}
			}
		}
	}()
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sc)
	}()
	s.M.changed(ctx)
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
