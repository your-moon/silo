package buildcache

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/your-moon/silo/internal/memo"
)

// GoProto is the protocol name Go GOCACHEPROG entries are stored under.
const GoProto = "go"

// gzipMinBytes is the smallest entry worth gzip-compressing over HTTP.
const gzipMinBytes = 1024

// whoGo verifies the caller from either the JOB-TOKEN header (used by silo gocacheprog and silo memo) or
// HTTP Basic auth password (same convention as Gradle).
func (s *Service) whoGo(r *http.Request) (memo.Project, error) {
	token := r.Header.Get("JOB-TOKEN")
	if token == "" {
		_, token, _ = r.BasicAuth()
	}
	return s.V.Verify(memo.WithClient(r.Context(), memo.ClientAddr(r)), token)
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc := strings.TrimSpace(strings.Split(part, ";")[0])
		if strings.EqualFold(enc, "gzip") {
			return true
		}
	}
	return false
}

// goGet fails open: a caller that cannot be identified, a bad key and a store error are all a miss (404),
// so Go just compiles locally.
func (s *Service) goGet(w http.ResponseWriter, r *http.Request) {
	p, err := s.whoGo(r)
	if err != nil {
		s.Store.Miss(GoProto)
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	key := r.PathValue("key")
	if r.Method == http.MethodHead {
		n, err := s.Store.StatFirst(p.ReadIdents(), GoProto, key)
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		return
	}
	f, n, err := s.Store.OpenFirst(p.ReadIdents(), GoProto, key)
	if err != nil {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Vary", "Accept-Encoding")
	if n >= gzipMinBytes && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			return
		}
		_, _ = io.Copy(gz, f)
		_ = gz.Close()
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	_, _ = io.Copy(w, f)
}

// goPut stores a Go build cache action index or output blob under the verified project's write namespace.
// Gzip-encoded request bodies (Content-Encoding: gzip) are transparently decompressed while enforcing the
// store's MaxEntry cap on the uncompressed size.
func (s *Service) goPut(w http.ResponseWriter, r *http.Request) {
	p, err := s.whoGo(r)
	switch {
	case memo.IsInvalid(err):
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	var body io.Reader = r.Body
	size := r.ContentLength
	isGzip := strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip")
	if isGzip {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "bad gzip body", http.StatusBadRequest)
			return
		}
		defer gz.Close()
		body = gz
		size = -1
	}
	switch err := s.Store.Put(p.WriteIdent(), GoProto, r.PathValue("key"), body, size); {
	case err == nil:
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, ErrTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrBadName):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case isGzip && (errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF)):
		http.Error(w, "bad gzip body", http.StatusBadRequest)
	default:
		http.Error(w, "store failed", http.StatusInternalServerError)
	}
}
