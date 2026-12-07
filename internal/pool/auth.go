package pool

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/agentcfg"
	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/fleet"
	"github.com/your-moon/silo/internal/hosts"
	"github.com/your-moon/silo/internal/ratelimit"
	"github.com/your-moon/silo/internal/report"
)

const (
	JoinPerMinute = 10
	maxJoinBody   = 4 << 10
	ShaHeader     = "X-Silo-Sha256"
	VersionHeader = "X-Silo-Version"
	serverMarker  = "@@SILO_SERVER@@"
)

// principal is who a bearer token belongs to.
type principal struct {
	host   string // a joined host's name; empty for the legacy shared token
	legacy bool
}

func bearer(header string) (string, bool) {
	t, ok := strings.CutPrefix(header, "Bearer ")
	return t, ok && t != ""
}

// whoIs resolves a bearer header: a joined host's own token, or the legacy
// shared token (unless it is turned off). status is 0 when ok.
func (s *Server) whoIs(header string) (p principal, status int, msg string) {
	tok, ok := bearer(header)
	if !ok {
		return p, http.StatusUnauthorized, "token required"
	}
	if h, ok := s.Hosts.ByToken(tok); ok {
		if h.Revoked {
			return p, http.StatusForbidden, "token revoked"
		}
		return principal{host: h.Name}, 0, ""
	}
	if !s.NoLegacy && tokenOK(s.Token, header) {
		return principal{legacy: true}, 0, ""
	}
	return p, http.StatusUnauthorized, "token required"
}

// mayPushAs enforces the binding: a host's token pushes only that host's
// snapshots; the legacy token only for hosts that have not joined.
func (s *Server) mayPushAs(p principal, snapHost string) (int, string) {
	if p.legacy {
		hs, err := s.Hosts.List()
		if err != nil { // cannot tell who has joined: never let the shared token through on a guess
			return http.StatusServiceUnavailable, "hosts.json is unreadable"
		}
		joined := false
		for _, h := range hs {
			joined = joined || h.Name == snapHost
		}
		if joined {
			return http.StatusForbidden, "host " + snapHost + " has its own token: the legacy token is refused for it"
		}
		return 0, ""
	}
	if p.host != snapHost {
		return http.StatusForbidden, "this token belongs to host " + p.host + ", not " + snapHost
	}
	return 0, ""
}

func (s *Server) enrollToken() string {
	if s.EnrollTokenFile == "" {
		return ""
	}
	b, err := os.ReadFile(s.EnrollTokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type joinRequest struct {
	EnrollToken string `json:"enroll_token"`
	Host        string `json:"host"`
	Force       bool   `json:"force"`
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	// Failed enroll-token checks are counted per client address, so one noisy address cannot lock the others out
	// and a correct token is never counted.
	addr := ratelimit.Addr(r)
	if s.joinFails.Blocked(addr, s.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many failed join attempts", http.StatusTooManyRequests)
		return
	}
	want := s.enrollToken()
	if want == "" {
		http.Error(w, "joining is not enabled on this server", http.StatusNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJoinBody)
	var req joinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad join request", http.StatusBadRequest)
		return
	}
	a, b := sha256.Sum256([]byte(want)), sha256.Sum256([]byte(req.EnrollToken))
	if subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		s.joinFails.Add(addr, s.Now())
		http.Error(w, "bad enroll token", http.StatusUnauthorized)
		return
	}
	if !ValidHost(req.Host) {
		http.Error(w, "invalid host name", http.StatusUnprocessableEntity)
		return
	}
	tok, err := s.Hosts.Enroll(req.Host, req.Force, s.Now())
	if errors.Is(err, hosts.ErrExists) {
		http.Error(w, "host "+req.Host+" already joined: join again with --force to rotate its token", http.StatusConflict)
		return
	}
	if errors.Is(err, hosts.ErrRevoked) {
		http.Error(w, "host "+req.Host+" is revoked: an operator must run `silo hosts delete "+req.Host+"` on the server before it can join again", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "enrolling failed", http.StatusInternalServerError)
		return
	}
	s.invalidate(req.Host)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"host": req.Host, "token": tok})
}

// ---- fleet.yaml, reloaded when the file changes ----

type fleetState struct {
	mu     sync.Mutex
	key    string // size+mtime of the file last tried
	cur    *fleet.Fleet
	errMsg string
}

// Fleet returns the current fleet.yaml, the last good one when the file on disk
// is invalid (with the error), or nil when there is no fleet file.
func (s *Server) Fleet() (*fleet.Fleet, string) {
	if s.FleetPath == "" {
		return nil, ""
	}
	st := &s.fleet
	st.mu.Lock()
	defer st.mu.Unlock()
	fi, err := os.Stat(s.FleetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			st.key, st.errMsg = "", ""
			return st.cur, ""
		}
		return st.cur, "fleet.yaml: " + err.Error()
	}
	key := fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
	if key != st.key {
		st.key = key
		fl, err := fleet.Load(s.FleetPath)
		if err != nil {
			st.errMsg = "fleet.yaml refused, serving the last good one: " + err.Error()
		} else {
			st.cur, st.errMsg = fl, ""
		}
	}
	return st.cur, st.errMsg
}

// cfgFor is the config a host's page is computed with: its merged fleet config,
// else the server's own.
func (s *Server) cfgFor(host string) *config.Config {
	if fl, _ := s.Fleet(); fl != nil {
		if r, err := fl.Resolve(host); err == nil {
			return r.Cfg
		}
	}
	return s.Cfg
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	host := r.PathValue("host")
	p, status, msg := s.whoIs(r.Header.Get("Authorization"))
	if status == 0 && (p.legacy || p.host != host) {
		status, msg = http.StatusForbidden, "a host token for "+host+" is required"
	}
	if status != 0 {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, msg, status)
		return
	}
	s.Hosts.Touch(host, s.Now())
	s.notePSI(host, r.Header.Get(agentcfg.IOFullHeader))
	fl, _ := s.Fleet()
	if fl == nil {
		http.Error(w, "no fleet.yaml on this server", http.StatusNotFound)
		return
	}
	res, err := fl.Resolve(host)
	if err != nil {
		http.Error(w, "cannot build this host's config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set(agentcfg.ShaHeader, res.SHA256)
	s.setPeersHeader(w, host)
	w.Write(res.YAML)
}

// ---- installer and binary ----

var reHostHeader = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)

func (s *Server) deployFS() fs.FS { return s.Deploy }

func (s *Server) installScript(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(s.deployFS(), "install.sh")
	if err != nil {
		http.Error(w, "no installer in this build", http.StatusNotFound)
		return
	}
	if !reHostHeader.MatchString(r.Host) { // the value lands in a shell script: plain host:port only
		http.Error(w, "bad Host header", http.StatusBadRequest)
		return
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	script := strings.Replace(string(b), serverMarker, scheme+"://"+r.Host, 1)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	io.WriteString(w, script)
}

var reDeployFile = regexp.MustCompile(`^(silo-[a-z]+\.(service|timer)|uninstall\.sh)$`)

func (s *Server) deployFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !reDeployFile.MatchString(name) || path.Base(name) != name {
		http.NotFound(w, r)
		return
	}
	b, err := fs.ReadFile(s.deployFS(), name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(b)
}

type binSum struct {
	mu   sync.Mutex
	path string
	mod  time.Time
	size int64
	sum  string
}

func (b *binSum) of(p string) (string, os.FileInfo, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return "", nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.path == p && b.mod.Equal(fi.ModTime()) && b.size == fi.Size() {
		return b.sum, fi, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", nil, err
	}
	b.path, b.mod, b.size, b.sum = p, fi.ModTime(), fi.Size(), hex.EncodeToString(h.Sum(nil))
	return b.sum, fi, nil
}

// binaryPath is the file served as /download/silo: --binary, else this
// server's own executable (a replaced binary shows up as "... (deleted)").
func (s *Server) binaryPath() (string, bool) {
	if s.BinaryPath != "" {
		return s.BinaryPath, true
	}
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(exe, " (deleted)"), runtime.GOOS == "linux" && runtime.GOARCH == "amd64"
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	p, ok := s.binaryPath()
	if !ok {
		http.Error(w, "this server is not linux/amd64 and has no --binary to hand out", http.StatusNotImplemented)
		return
	}
	sum, fi, err := s.binSum.of(p)
	if err != nil {
		http.Error(w, "binary not readable", http.StatusInternalServerError)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.Error(w, "binary not readable", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set(ShaHeader, sum)
	w.Header().Set(VersionHeader, s.Version)
	http.ServeContent(w, r, "silo", fi.ModTime(), f)
}

// ---- what the page knows about each host ----

func (s *Server) meta(names []string) map[string]report.HostMeta {
	out := map[string]report.HostMeta{}
	fl, _ := s.Fleet()
	for _, n := range names {
		m := report.HostMeta{}
		if h, ok := s.Hosts.Get(n); ok {
			m.Joined, m.Revoked = true, h.Revoked
		} else {
			m.Legacy = true
		}
		m.NewHost = fl != nil && !fl.Listed(n)
		out[n] = m
	}
	return out
}
