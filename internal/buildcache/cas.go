package buildcache

import "net/http"

// CASProto is the protocol name entries of the plain HTTP cache are stored under.
const CASProto = "cas"

// registerCAS adds the HTTP cache Bazel speaks (--remote_cache=<server>), which any tool that can GET and PUT
// can use: blobs by content hash under /cas/, action results under /ac/. The server does not check that a
// blob matches its hash; Bazel does.
func (s *Service) registerCAS(mux *http.ServeMux) {
	s.route(mux, "/cas/{key}", CASProto, octetStream, func(r *http.Request) string { return "cas-" + r.PathValue("key") })
	s.route(mux, "/ac/{key}", CASProto, octetStream, func(r *http.Request) string { return "ac-" + r.PathValue("key") })
}
