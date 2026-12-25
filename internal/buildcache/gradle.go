package buildcache

import (
	"net/http"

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

// Register adds the protocol adapters.
func (s *Service) Register(mux *http.ServeMux) {
	key := func(r *http.Request) string { return r.PathValue("key") }
	s.route(mux, "/gradle/cache/{key}", GradleProto, "application/vnd.gradle.build-cache-artifact.v1", key)
	s.route(mux, "/go/cache/{key}", GoProto, octetStream, key)
	mux.HandleFunc("GET /go/cache/action/{aid}", s.goAction)
	mux.HandleFunc("PUT /go/cache/action/{aid}", s.goPutAction)
	s.registerTurbo(mux)
	s.registerSccache(mux)
	s.registerCAS(mux)
}
