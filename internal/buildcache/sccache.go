package buildcache

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
)

// SccacheProto is the protocol name sccache entries are stored under.
const SccacheProto = "sccache"

// registerSccache adds as much WebDAV as sccache's client uses (SCCACHE_WEBDAV_ENDPOINT=<server>/sccache).
// Before each PUT it looks for the parent directory with PROPFIND and creates it with MKCOL when it is not
// there. The store has no directories, so every one exists: that saves the MKCOLs, a request per level.
func (s *Service) registerSccache(mux *http.ServeMux) {
	s.route(mux, "/sccache/{path...}", SccacheProto, octetStream, func(r *http.Request) string { return sccacheKey(r.PathValue("path")) })
	mux.HandleFunc("MKCOL /sccache/{path...}", s.sccacheMkcol)
	mux.HandleFunc("PROPFIND /sccache/{path...}", s.sccachePropfind)
}

// sccacheKey maps the path of an entry (a/b/c/abc123..., or .sccache_check, which sccache writes at its start)
// to a store key: the parts joined with "_". It is empty, which no store accepts, for a directory and for a
// path with "..".
func sccacheKey(path string) string {
	if strings.HasSuffix(path, "/") || !cleanDir(path) {
		return ""
	}
	var parts []string
	for _, p := range strings.Split(path, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	key := strings.Join(parts, "_")
	if strings.HasPrefix(key, ".") {
		key = "dot" + key // a store key starts with a letter or a digit
	}
	return key
}

func cleanDir(path string) bool {
	for _, p := range strings.Split(path, "/") {
		if p == ".." {
			return false
		}
	}
	return true
}

func (s *Service) sccacheMkcol(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.whoWrites(w, r); !ok {
		return
	}
	if !cleanDir(r.PathValue("path")) {
		http.Error(w, ErrBadName.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// sccachePropfind describes the one resource asked for, whatever the Depth: a path that ends in "/" is a
// directory, any other an entry.
func (s *Service) sccachePropfind(w http.ResponseWriter, r *http.Request) {
	p, ok := s.whoWrites(w, r) // the client asks before a write
	if !ok {
		return
	}
	path := r.PathValue("path")
	if !cleanDir(path) {
		http.Error(w, ErrBadName.Error(), http.StatusBadRequest)
		return
	}
	props := "<D:resourcetype><D:collection/></D:resourcetype>"
	if path != "" && !strings.HasSuffix(path, "/") {
		n, err := s.Store.StatFirst(p.ReadIdents(), SccacheProto, sccacheKey(path))
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		props = fmt.Sprintf("<D:resourcetype/><D:getcontentlength>%d</D:getcontentlength>", n)
	}
	var href strings.Builder
	_ = xml.EscapeText(&href, []byte(r.URL.EscapedPath()))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop><D:getlastmodified>%s</D:getlastmodified>%s</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>
`, href.String(), s.Store.Now().UTC().Format(http.TimeFormat), props)
}
