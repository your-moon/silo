package buildcache

import (
	"compress/flate"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/your-moon/silo/internal/memo"
)

const octetStream = "application/octet-stream"

// streamPrefixes are the routes that carry entries, of every adapter.
var streamPrefixes = []string{"/gradle/cache/", "/go/cache/", "/v8/artifacts/", "/sccache/", "/cas/", "/ac/"}

// IsStreamPath reports whether path is a build cache route, whose bodies can take longer than an API answer.
func IsStreamPath(path string) bool {
	for _, p := range streamPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// jobToken is the caller's CI job token, wherever its tool can put one: the JOB-TOKEN header, a Bearer token
// or the Basic-auth password (the user name is anything).
func jobToken(r *http.Request) string {
	if t := r.Header.Get("JOB-TOKEN"); t != "" {
		return t
	}
	if scheme, t, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(t)
	}
	_, t, _ := r.BasicAuth()
	return t
}

// who asks GitLab which project the caller's job token belongs to.
func (s *Service) who(r *http.Request) (memo.Project, error) {
	return s.V.Verify(memo.WithClient(r.Context(), memo.ClientAddr(r)), jobToken(r))
}

// whoWrites is who for a write: a caller that cannot be identified is answered with an error.
func (s *Service) whoWrites(w http.ResponseWriter, r *http.Request) (memo.Project, bool) {
	p, err := s.who(r)
	switch {
	case memo.IsInvalid(err):
		w.Header().Set("WWW-Authenticate", `Basic realm="silo"`)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return p, false
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return p, false
	}
	return p, true
}

// route serves GET, HEAD and PUT of proto's entries on pattern. key gives the store key of a request; one the
// store does not accept is a miss on a read and a 400 on a write.
func (s *Service) route(mux *http.ServeMux, pattern, proto, contentType string, key func(*http.Request) string) {
	mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) { s.get(w, r, proto, contentType, key(r)) })
	mux.HandleFunc("PUT "+pattern, func(w http.ResponseWriter, r *http.Request) { s.put(w, r, proto, key(r)) })
}

// get fails open: a caller that cannot be identified, a bad key and a store error are all a miss (404), so the
// tool just builds. It answers HEAD too, without counting or touching.
func (s *Service) get(w http.ResponseWriter, r *http.Request, proto, contentType, key string) {
	p, err := s.who(r)
	if err != nil {
		s.Store.Miss(proto)
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodHead {
		n, err := s.Store.StatFirst(p.ReadIdents(), proto, key)
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		return
	}
	b, err := s.Store.OpenBlob(p.ReadIdents(), proto, key)
	if err != nil {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	defer b.Close()
	sendBlob(w, r, b, contentType)
}

// put stores the body under the verified project's write namespace. It never drops an entry silently: every
// failure is a 4xx or 5xx, which the tools log and build on. A gzip-encoded body is decoded first, so the cap
// holds for the uncompressed size.
func (s *Service) put(w http.ResponseWriter, r *http.Request, proto, key string) {
	p, ok := s.whoWrites(w, r)
	if !ok {
		return
	}
	body, size, isGzip, err := requestBody(r)
	if err != nil {
		http.Error(w, "bad gzip body", http.StatusBadRequest)
		return
	}
	if err := s.Store.Put(p.WriteIdent(), proto, key, body, size); err != nil {
		storeError(w, err, isGzip)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// requestBody is the uncompressed body of a write and its size, -1 when that is not known.
func requestBody(r *http.Request) (body io.Reader, size int64, isGzip bool, err error) {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		return r.Body, r.ContentLength, false, nil
	}
	gz, err := gzip.NewReader(r.Body)
	return gz, -1, true, err
}

// storeError answers a write that Store.Put refused or could not finish.
func storeError(w http.ResponseWriter, err error, isGzip bool) {
	switch {
	case errors.Is(err, ErrTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrBadName):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case isGzip && isBadGzip(err):
		http.Error(w, "bad gzip body", http.StatusBadRequest)
	default:
		http.Error(w, "store failed", http.StatusInternalServerError)
	}
}

func isBadGzip(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &corrupt)
}
