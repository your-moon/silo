package buildcache

import (
	"io"
	"net/http"
)

// TurboProto is the protocol name Turborepo artifacts are stored under.
const TurboProto = "turbo"

// registerTurbo adds Turborepo's remote cache API (TURBO_API=<server>, the job token as TURBO_TOKEN). The team
// query parameters are ignored: the job token says whose artifact it is. So are x-artifact-duration and
// x-artifact-tag; without the tag, a repository that signs its artifacts takes every answer as a miss.
func (s *Service) registerTurbo(mux *http.ServeMux) {
	mux.HandleFunc("GET /v8/artifacts/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"enabled"}`)
	})
	s.route(mux, "/v8/artifacts/{hash}", TurboProto, octetStream, func(r *http.Request) string { return r.PathValue("hash") })
}
