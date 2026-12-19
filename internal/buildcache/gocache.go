package buildcache

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/your-moon/silo/internal/memo"
)

// GoProto is the protocol name Go GOCACHEPROG entries are stored under.
const GoProto = "go"

// whoGo identifies the caller from either the JOB-TOKEN header (used by silo gocacheprog and silo memo) or
// HTTP Basic auth password (same convention as Gradle).
func (s *Service) whoGo(r *http.Request) (string, error) {
	token := r.Header.Get("JOB-TOKEN")
	if token == "" {
		_, token, _ = r.BasicAuth()
	}
	p, err := s.V.Verify(memo.WithClient(r.Context(), memo.ClientAddr(r)), token)
	if err != nil {
		return "", err
	}
	return p.Ident(), nil
}

// goGet fails open: a caller that cannot be identified, a bad key and a store error are all a miss (404),
// so Go just compiles locally.
func (s *Service) goGet(w http.ResponseWriter, r *http.Request) {
	ns, err := s.whoGo(r)
	if err != nil {
		s.Store.Miss(GoProto)
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	key := r.PathValue("key")
	if r.Method == http.MethodHead {
		n, err := s.Store.Stat(ns, GoProto, key)
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		return
	}
	f, n, err := s.Store.Open(ns, GoProto, key)
	if err != nil {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	io.Copy(w, f)
}

// goPut stores a Go build cache action index or output blob under the verified project's namespace.
func (s *Service) goPut(w http.ResponseWriter, r *http.Request) {
	ns, err := s.whoGo(r)
	switch {
	case memo.IsInvalid(err):
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch err := s.Store.Put(ns, GoProto, r.PathValue("key"), r.Body, r.ContentLength); {
	case err == nil:
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, ErrTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrBadName):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "store failed", http.StatusInternalServerError)
	}
}
