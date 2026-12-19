package buildcache

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/your-moon/silo/internal/memo"
)

// GradleProto is the protocol name Gradle entries are stored under.
const GradleProto = "gradle"

// Service is the HTTP side of the store: it identifies the caller with GitLab (the memo's Verifier, the same
// token cache) and hands each protocol adapter the namespace to use.
type Service struct {
	Store *Store
	V     *memo.Verifier
}

func NewService(dir string, maxEntry int64, v *memo.Verifier) *Service {
	return &Service{Store: NewStore(dir, maxEntry), V: v}
}

// Register adds the protocol adapters (Gradle HTTP build cache and Go GOCACHEPROG HTTP cache).
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /gradle/cache/{key}", s.gradleGet)
	mux.HandleFunc("HEAD /gradle/cache/{key}", s.gradleGet)
	mux.HandleFunc("PUT /gradle/cache/{key}", s.gradlePut)
	mux.HandleFunc("GET /go/cache/{key}", s.goGet)
	mux.HandleFunc("HEAD /go/cache/{key}", s.goGet)
	mux.HandleFunc("PUT /go/cache/{key}", s.goPut)
}

// who is the namespace of the job whose token is the Basic-auth password (the user name is anything).
func (s *Service) who(r *http.Request) (string, error) {
	_, token, _ := r.BasicAuth()
	p, err := s.V.Verify(memo.WithClient(r.Context(), memo.ClientAddr(r)), token)
	if err != nil {
		return "", err
	}
	return p.Ident(), nil
}

// gradleGet fails open: a caller that cannot be identified, a bad key and a store error are all a miss (404),
// so Gradle just builds.
func (s *Service) gradleGet(w http.ResponseWriter, r *http.Request) {
	ns, err := s.who(r)
	if err != nil {
		s.Store.Miss(GradleProto)
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	key := r.PathValue("key")
	if r.Method == http.MethodHead {
		n, err := s.Store.Stat(ns, GradleProto, key)
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		return
	}
	f, n, err := s.Store.Open(ns, GradleProto, key)
	if err != nil {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/vnd.gradle.build-cache-artifact.v1")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	io.Copy(w, f)
}

// gradlePut never drops an entry silently: every failure is a 4xx or 5xx, which Gradle logs and builds on.
func (s *Service) gradlePut(w http.ResponseWriter, r *http.Request) {
	ns, err := s.who(r)
	switch {
	case memo.IsInvalid(err):
		w.Header().Set("WWW-Authenticate", `Basic realm="silo"`)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	switch err := s.Store.Put(ns, GradleProto, r.PathValue("key"), r.Body, r.ContentLength); {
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
