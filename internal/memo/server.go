package memo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/your-moon/silo/internal/ratelimit"
)

const (
	// TokenTTL is how long a verified job token is believed: the job's lifetime, capped.
	TokenTTL = time.Hour
	// verifyTimeout bounds one call to GitLab.
	verifyTimeout = 4 * time.Second
	maxBody       = 4 << 10
	maxCache      = 20000
	// refusedTTL is how long a token GitLab refused is refused again without asking: a garbage token sent in a
	// loop costs one GitLab call a minute, not one per request.
	refusedTTL = 60 * time.Second
	// maxFetch caps the GitLab calls in flight at once; a verification waits for a slot at most verifyTimeout.
	maxFetch = 8
	// VerifyPerMinute is how many GitLab verifications one client address may start a minute (answers from the
	// cache or from the refused list do not count).
	VerifyPerMinute = 120
)

// Project is who a job token belongs to, as GitLab says.
type Project struct {
	ID             int64  // pipeline.project_id: the identity that isolates projects
	Label          string // path_with_namespace when GitLab gave it, else empty
	Ref            string // branch or tag name (job.ref)
	DefaultBranch  string // project.default_branch when GitLab gave it
	Tag            bool   // job.tag
	PipelineSource string // job.pipeline.source (e.g. "push", "merge_request_event")
}

// Ident is the store's primary namespace for the project.
func (p Project) Ident() string { return fmt.Sprintf("p%d", p.ID) }

// IsPrimary reports whether this job runs on the project's default branch or a tag (and not a merge-request
// pipeline), so it may write to the project's primary build cache namespace. When GitLab did not report a ref
// or default branch, it defaults to true for compatibility.
func (p Project) IsPrimary() bool {
	if p.PipelineSource == "merge_request_event" {
		return false
	}
	if p.Tag || p.Ref == "" || p.DefaultBranch == "" {
		return true
	}
	return p.Ref == p.DefaultBranch
}

// WriteIdent is the build cache namespace a PUT writes into: primary jobs write to p<id>; non-default
// branches and merge-request pipelines write to p<id>_branch so they cannot poison the default branch's cache.
func (p Project) WriteIdent() string {
	if p.IsPrimary() {
		return p.Ident()
	}
	return p.Ident() + "_branch"
}

// ReadIdents are the build cache namespaces a GET/HEAD checks, in order. Non-primary jobs check their branch
// namespace first and fall back to the primary namespace so they still hit warm default-branch caches.
func (p Project) ReadIdents() []string {
	if p.IsPrimary() {
		return []string{p.Ident()}
	}
	return []string{p.Ident() + "_branch", p.Ident()}
}

var (
	errTooManyVerifications = errors.New("too many token verifications from this address")
	errTokenInvalid         = errors.New("job token not accepted by GitLab")
	errNoGitLab             = errors.New("GitLab not reachable or not configured")
)

// IsInvalid reports whether err says GitLab refused the token (as opposed to GitLab being unreachable).
func IsInvalid(err error) bool { return errors.Is(err, errTokenInvalid) }

// Verifier asks GitLab who a job token is. Nothing is trusted that GitLab did not say: a token is only
// ever sent to the configured gitlab_url, and a verified one is remembered for TokenTTL, keyed by its hash.
type Verifier struct {
	URL    func() string // gitlab_url of fleet.yaml, empty: not configured
	Client *http.Client
	Now    func() time.Time

	mu       sync.Mutex
	cache    map[[32]byte]cached
	refused  map[[32]byte]time.Time // tokens GitLab refused, until when they are refused without asking
	sem      chan struct{}          // one slot per GitLab call in flight (maxFetch)
	perAddr  ratelimit.Keyed        // GitLab verifications started per client address
	flight   map[[32]byte]*call     // verifications in progress: one GitLab call per token, however many askers
	bgActive int                    // background verifications started by Background
	bg       sync.WaitGroup
}

// call is one verification in progress; its waiters read p and err after done is closed.
type call struct {
	done chan struct{}
	p    Project
	err  error
}

// maxBackground bounds the verifications a stream of unverified lookups can start on GitLab.
const maxBackground = 64

type cached struct {
	p       Project
	expires time.Time
}

func NewVerifier(url func() string) *Verifier {
	return &Verifier{URL: url, Client: &http.Client{Timeout: verifyTimeout}, Now: time.Now, cache: map[[32]byte]cached{}, refused: map[[32]byte]time.Time{}, flight: map[[32]byte]*call{},
		sem: make(chan struct{}, maxFetch), perAddr: ratelimit.Keyed{N: VerifyPerMinute, Window: time.Minute}}
}

type clientKey struct{}

// WithClient names the client address a Verify is for, for the per-address limit. A context without one
// (tests, internal callers) is not limited.
func WithClient(ctx context.Context, addr string) context.Context {
	return context.WithValue(ctx, clientKey{}, addr)
}

// ClientAddr is the address of r's TCP peer, for WithClient.
func ClientAddr(r *http.Request) string { return ratelimit.Addr(r) }

// isRefused reports whether GitLab refused this token within refusedTTL.
func (v *Verifier) isRefused(sum [32]byte) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	until, ok := v.refused[sum]
	if ok && !v.Now().Before(until) {
		delete(v.refused, sum)
		return false
	}
	return ok
}

func (v *Verifier) remember(sum [32]byte, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.refused) >= maxCache {
		for k, until := range v.refused {
			if !now.Before(until) {
				delete(v.refused, k)
			}
		}
		if len(v.refused) >= maxCache {
			v.refused = map[[32]byte]time.Time{}
		}
	}
	v.refused[sum] = now.Add(refusedTTL)
}

func (v *Verifier) sum(base, token string) [32]byte {
	return sha256.Sum256([]byte(base + "\x00" + token))
}

// Configured reports whether gitlab_url is set. Without it, reads miss and writes are refused.
func (v *Verifier) Configured() bool {
	return strings.TrimRight(v.URL(), "/") != ""
}

// IsRefused reports whether token was recently refused by GitLab.
func (v *Verifier) IsRefused(token string) bool {
	base := strings.TrimRight(v.URL(), "/")
	if token == "" || base == "" {
		return false
	}
	return v.isRefused(v.sum(base, token))
}

// Cached returns the project of a token that was verified within TokenTTL, without asking anyone.
func (v *Verifier) Cached(token string) (Project, bool) {
	base := strings.TrimRight(v.URL(), "/")
	if token == "" || base == "" {
		return Project{}, false
	}
	sum := v.sum(base, token)
	v.mu.Lock()
	c, ok := v.cache[sum]
	v.mu.Unlock()
	if ok && v.Now().Before(c.expires) {
		return c.p, true
	}
	return Project{}, false
}

// Background starts verifying token without making the caller wait and calls then with the answer. A token
// that is already verified calls then at once (in the caller's goroutine); when too many verifications are
// running, the request is dropped and then is never called: the caller's later write verifies for itself.
func (v *Verifier) Background(addr, token string, then func(Project, error)) {
	if p, ok := v.Cached(token); ok {
		then(p, nil)
		return
	}
	v.mu.Lock()
	if v.bgActive >= maxBackground {
		v.mu.Unlock()
		return
	}
	v.bgActive++
	v.bg.Add(1)
	v.mu.Unlock()
	go func() {
		defer v.bg.Done()
		p, err := v.Verify(WithClient(context.Background(), addr), token)
		v.mu.Lock()
		v.bgActive--
		v.mu.Unlock()
		then(p, err)
	}()
}

// Wait blocks until every Background verification has finished (tests).
func (v *Verifier) Wait() { v.bg.Wait() }

// Verify returns the project of a running job's token. errTokenInvalid when GitLab refuses the token,
// errNoGitLab for every other reason it cannot tell (no gitlab_url, unreachable, odd answer). Concurrent
// calls for one token share one GitLab call.
func (v *Verifier) Verify(ctx context.Context, token string) (Project, error) {
	if token == "" {
		return Project{}, errTokenInvalid
	}
	base := strings.TrimRight(v.URL(), "/")
	if base == "" {
		return Project{}, errNoGitLab
	}
	if p, ok := v.Cached(token); ok {
		return p, nil
	}
	sum := v.sum(base, token)
	if v.isRefused(sum) {
		return Project{}, errTokenInvalid
	}
	v.mu.Lock()
	c := v.flight[sum]
	if c == nil {
		// A new GitLab call: the client address pays for it (joining a call in progress is free).
		if addr, ok := ctx.Value(clientKey{}).(string); ok && !v.perAddr.Allow(addr, v.Now()) {
			v.mu.Unlock()
			return Project{}, errTooManyVerifications
		}
		c = &call{done: make(chan struct{})}
		v.flight[sum] = c
		go func() {
			// The client may give up (its timeout is shorter than GitLab's worst): finish and cache anyway.
			c.p, c.err = v.fetch(base, sum, token)
			v.mu.Lock()
			delete(v.flight, sum)
			v.mu.Unlock()
			close(c.done)
		}()
	}
	v.mu.Unlock()
	select {
	case <-c.done:
		return c.p, c.err
	case <-ctx.Done():
		return Project{}, errNoGitLab
	}
}

// fetch asks GitLab and caches a verified answer.
func (v *Verifier) fetch(base string, sum [32]byte, token string) (Project, error) {
	now := v.Now()
	ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	defer cancel()
	select { // at most maxFetch GitLab calls at once, the others wait their turn (bounded by verifyTimeout)
	case v.sem <- struct{}{}:
		defer func() { <-v.sem }()
	case <-ctx.Done():
		return Project{}, errNoGitLab
	}
	var job struct {
		Status   string `json:"status"`
		Ref      string `json:"ref"`
		Tag      bool   `json:"tag"`
		Pipeline struct {
			ProjectID int64  `json:"project_id"`
			Source    string `json:"source"`
		} `json:"pipeline"`
		Project struct {
			Path          string `json:"path_with_namespace"`
			DefaultBranch string `json:"default_branch"`
		} `json:"project"`
	}
	code, err := v.getJSON(ctx, base+"/api/v4/job", token, &job)
	switch {
	case err != nil:
		return Project{}, errNoGitLab
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		v.remember(sum, now)
		return Project{}, errTokenInvalid
	case code != http.StatusOK || job.Pipeline.ProjectID <= 0:
		return Project{}, errNoGitLab
	case job.Status != "" && job.Status != "running":
		v.remember(sum, now)
		return Project{}, errTokenInvalid // a finished job's token is no credential
	}
	p := Project{
		ID:             job.Pipeline.ProjectID,
		Label:          job.Project.Path,
		Ref:            job.Ref,
		DefaultBranch:  job.Project.DefaultBranch,
		Tag:            job.Tag,
		PipelineSource: job.Pipeline.Source,
	}
	if p.Label == "" || (p.Ref != "" && p.DefaultBranch == "" && p.PipelineSource != "merge_request_event" && !p.Tag) {
		var pr struct {
			Path          string `json:"path_with_namespace"`
			DefaultBranch string `json:"default_branch"`
		}
		if code, err := v.getJSON(ctx, fmt.Sprintf("%s/api/v4/projects/%d", base, p.ID), token, &pr); err == nil && code == http.StatusOK {
			if p.Label == "" {
				p.Label = pr.Path
			}
			if p.DefaultBranch == "" {
				p.DefaultBranch = pr.DefaultBranch
			}
		}
	}
	v.mu.Lock()
	if len(v.cache) >= maxCache {
		for k, c := range v.cache {
			if !now.Before(c.expires) {
				delete(v.cache, k)
			}
		}
		if len(v.cache) >= maxCache {
			v.cache = map[[32]byte]cached{}
		}
	}
	v.cache[sum] = cached{p, now.Add(TokenTTL)}
	v.mu.Unlock()
	return p, nil
}

func (v *Verifier) getJSON(ctx context.Context, url, token string, into any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("JOB-TOKEN", token)
	resp, err := v.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

// Service is the server side of the memo: its routes and the page numbers.
type Service struct {
	Store *Store
	V     *Verifier
}

func NewService(dir string, gitlabURL func() string) *Service {
	return &Service{Store: NewStore(dir), V: NewVerifier(gitlabURL)}
}

// Register adds the memo routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/memo/{key}", s.get)
	mux.HandleFunc("POST /api/v1/memo/{key}", s.post)
	mux.HandleFunc("GET /api/v1/memo/{key}/artifact", s.getArtifact)
	mux.HandleFunc("PUT /api/v1/memo/{key}/artifact", s.putArtifact)
}

// ClaimHeader carries the project id the client says it belongs to (CI_PROJECT_ID) on a lookup.
const ClaimHeader = "Silo-Project-Id"

// ArtifactHeader carries the sha256 of an artifact: on a PUT what the body must hash to, on a GET the one the
// client's record names.
const ArtifactHeader = "Silo-Artifact-Sha256"

// artifactTimeout replaces the server's shorter deadline for the transfer of one artifact.
const artifactTimeout = 5 * time.Minute

// find is the record a verified job may see: its branch namespace first, then the default branch's. Only records
// with an artifact are ever written to a branch namespace, so for every other step this is one read of p.Ident().
func (s *Service) find(p Project, key string) (Record, bool) {
	for _, ns := range p.ReadIdents() {
		if rec, ok := s.Store.Peek(ns, key); ok {
			return rec, true
		}
	}
	return Record{}, false
}

// answerVerified answers a lookup of a verified job and counts it for the project, whatever the namespace.
func (s *Service) answerVerified(w http.ResponseWriter, p Project, key string) {
	s.Store.SetLabel(p.Ident(), p.Label)
	rec, ok := s.find(p, key)
	s.Store.Count(p.Ident(), rec, ok)
	s.answer(w, rec, ok)
}

// get answers 200 with the record, or 404 for every kind of miss: no record, a bad token, GitLab
// unreachable. A reader that cannot be identified learns nothing and the client runs its command.
//
// A lookup does not wait for GitLab (a round trip over a slow link can take ~700 ms, longer than the rest of a hit).
// When the token is not verified yet and the client claims a project (ClaimHeader), the answer comes at once
// from that project's records and the token is verified in the background, so the record POST that follows
// a run finds it cached. This is safe to read unverified because the key is a sha256 of the step's inputs:
// without those inputs it cannot be guessed, and a job that claims a project that is not its own can only
// read keys it could compute itself, from that project's records, never write one. Nothing is counted for
// the page and no directory is made until the verified project equals the claim, so a false claim leaves no
// trace but a log line. A token that is already verified is never trusted for another project than its own
// (a mismatch is a miss and a log line). Writes (post) are verified exactly as before.
func (s *Service) get(w http.ResponseWriter, r *http.Request) {
	key, token := r.PathValue("key"), r.Header.Get("JOB-TOKEN")
	if !ValidKey(key) {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	claimed, _ := strconv.ParseInt(r.Header.Get(ClaimHeader), 10, 64)
	reqID := r.Header.Get("X-Request-Id") // read now: the background callback outlives the request
	if p, ok := s.V.Cached(token); ok {
		if claimed != 0 && claimed != p.ID {
			s.logMismatch(reqID, claimed, p.ID)
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		s.answerVerified(w, p, key)
		return
	}
	if claimed <= 0 || token == "" {
		p, err := s.V.Verify(WithClient(r.Context(), ClientAddr(r)), token) // an old client: nothing to answer from before GitLab says
		if err != nil {
			http.Error(w, "miss", http.StatusNotFound)
			return
		}
		s.answerVerified(w, p, key)
		return
	}
	if !s.V.Configured() || s.V.IsRefused(token) {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	ident := Project{ID: claimed}.Ident()
	rec, ok := s.Store.Peek(ident, key)
	if !ok {
		// Only a branch has it. A default-branch job must not be given that, and a claim does not say which branch
		// the job is on, so this one lookup waits for GitLab.
		branch := Project{ID: claimed, PipelineSource: "merge_request_event"}.WriteIdent()
		if _, onBranch := s.Store.Peek(branch, key); onBranch {
			p, err := s.V.Verify(WithClient(r.Context(), ClientAddr(r)), token)
			if err == nil && p.ID != claimed {
				s.logMismatch(reqID, claimed, p.ID)
			}
			if err != nil || p.ID != claimed {
				http.Error(w, "miss", http.StatusNotFound)
				return
			}
			s.answerVerified(w, p, key)
			return
		}
	}
	s.V.Background(ClientAddr(r), token, func(p Project, err error) {
		switch {
		case err != nil: // refused or unreachable: nothing is counted, nothing is made
		case p.ID != claimed:
			s.logMismatch(reqID, claimed, p.ID)
		default:
			s.Store.SetLabel(ident, p.Label)
			s.Store.Count(ident, rec, ok)
		}
	})
	s.answer(w, rec, ok)
}

func (s *Service) answer(w http.ResponseWriter, rec Record, ok bool) {
	if !ok {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rec)
}

var logger = newLogger()

// newLogger writes one JSON object per line (constant message, values in fields, never a token).
func newLogger() *slog.Logger {
	env := os.Getenv("SILO_ENV")
	if env == "" {
		env = "unknown"
	}
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "@timestamp"
		case slog.MessageKey:
			a.Key = "message"
		}
		return a
	}})
	return slog.New(h).With("service", "silo", "env", env, "logger", "memo")
}

func (s *Service) logMismatch(id string, claimed, verified int64) {
	logger.Warn("memo_project_claim_mismatch", "request_id", requestID(id), "claimed_project_id", claimed, "verified_project_id", verified)
}

func requestID(id string) string {
	if id == "" {
		return "none"
	}
	return id
}

// writer verifies the job behind a write. When it cannot, it has answered and ok is false.
func (s *Service) writer(w http.ResponseWriter, r *http.Request) (p Project, ok bool) {
	p, err := s.V.Verify(WithClient(r.Context(), ClientAddr(r)), r.Header.Get("JOB-TOKEN"))
	switch {
	case errors.Is(err, errTokenInvalid):
		http.Error(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, errTooManyVerifications):
		w.Header().Set("Retry-After", "60")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	}
	return p, err == nil
}

// getArtifact sends the outputs of a passed step. Unlike a lookup it always waits for GitLab: this is a build's
// content, and which namespaces the job may read depends on its branch. Every failure is a miss (404).
func (s *Service) getArtifact(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !ValidKey(key) {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	p, err := s.V.Verify(WithClient(r.Context(), ClientAddr(r)), r.Header.Get("JOB-TOKEN"))
	if err != nil {
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	// The branch and the default branch can both have this key with different bytes: send the ones the client's
	// record names.
	want := r.Header.Get(ArtifactHeader)
	for _, ns := range p.ReadIdents() {
		rec, ok := s.Store.Peek(ns, key)
		if !ok || rec.ArtifactSHA256 == "" || (want != "" && want != rec.ArtifactSHA256) {
			continue
		}
		f, n, err := s.Store.OpenArtifact(ns, key)
		if err != nil {
			continue
		}
		defer f.Close()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(artifactTimeout))
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		w.Header().Set(ArtifactHeader, rec.ArtifactSHA256)
		io.Copy(w, f)
		return
	}
	http.Error(w, "miss", http.StatusNotFound)
}

// putArtifact stores a step's outputs in the job's own namespace. Nothing is served before the record that names
// them is posted.
func (s *Service) putArtifact(w http.ResponseWriter, r *http.Request) {
	key, sha := r.PathValue("key"), r.Header.Get(ArtifactHeader)
	if !ValidKey(key) || !ValidKey(sha) { // both are a sha256 in hex
		http.Error(w, "bad key or "+ArtifactHeader, http.StatusBadRequest)
		return
	}
	p, ok := s.writer(w, r)
	if !ok {
		return
	}
	if claimed, _ := strconv.ParseInt(r.Header.Get(ClaimHeader), 10, 64); claimed != 0 && claimed != p.ID {
		http.Error(w, "the artifact names another project than the token's", http.StatusForbidden)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(artifactTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(artifactTimeout))
	var netErr *bodyError
	switch err := s.Store.PutArtifact(p.WriteIdent(), key, bodyReader{r.Body}, r.ContentLength, sha); {
	case err == nil:
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, ErrTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, errArtifactSHA), errors.As(err, &netErr):
		http.Error(w, "the artifact did not arrive whole", http.StatusBadRequest)
	default:
		logger.Error("memo_artifact_store_failed", "request_id", requestID(r.Header.Get("X-Request-Id")), "project_id", p.ID, "error", err)
		http.Error(w, "store failed", http.StatusInternalServerError)
	}
}

// bodyReader marks the errors of reading a request, so that a client that hung up is not taken for a full disk.
type bodyReader struct{ r io.Reader }

type bodyError struct{ err error }

func (e *bodyError) Error() string { return e.err.Error() }

func (b bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		err = &bodyError{err}
	}
	return n, err
}

// post stores a pass. The project is the one GitLab says the token belongs to; a body that names another
// project is refused.
func (s *Service) post(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !ValidKey(key) {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	p, ok := s.writer(w, r)
	if !ok {
		return
	}
	var body struct {
		Name      string  `json:"name"`
		Project   string  `json:"project"`
		ProjectID int64   `json:"project_id"`
		Host      string  `json:"host"`
		JobID     int64   `json:"job_id"`
		DurationS float64 `json:"duration_s"`

		ArtifactSHA256 string `json:"artifact_sha256"`
		ArtifactSize   int64  `json:"artifact_size"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if (body.ProjectID != 0 && body.ProjectID != p.ID) || (p.Label != "" && body.Project != "" && body.Project != p.Label) {
		http.Error(w, "the record names another project than the token's", http.StatusForbidden)
		return
	}
	if body.DurationS < 0 || body.DurationS > 7*24*3600 {
		http.Error(w, "bad duration", http.StatusBadRequest)
		return
	}
	label := p.Label
	if label == "" {
		label = clip(body.Project, 200) // cosmetic only: GitLab did not give a path, the id is the identity
	}
	rec := Record{Name: clip(body.Name, 200), Host: clip(body.Host, 100), JobID: body.JobID, DurationS: body.DurationS, Label: label}
	if body.ArtifactSHA256 != "" {
		s.postOutputs(w, p, key, rec, body.ArtifactSHA256, body.ArtifactSize)
		return
	}
	// Every branch writes plain records to the project's one namespace; none may take away the outputs there.
	if old, ok := s.Store.Peek(p.Ident(), key); ok && old.ArtifactSHA256 != "" {
		http.Error(w, "this key has a record with outputs", http.StatusConflict)
		return
	}
	if err := s.Store.Put(p.Ident(), key, rec); err != nil {
		http.Error(w, "store failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// postOutputs stores the record of a step with outputs next to them: in the job's own namespace, so a branch never
// decides what the default branch restores.
func (s *Service) postOutputs(w http.ResponseWriter, p Project, key string, rec Record, sha string, size int64) {
	if !ValidKey(sha) {
		http.Error(w, "bad artifact_sha256", http.StatusBadRequest)
		return
	}
	// Two jobs that ran the same step at once can overwrite each other's artifact between its upload and its record.
	// The size catches most of that here; the client's sha256 check catches the rest and runs the command.
	f, n, err := s.Store.OpenArtifact(p.WriteIdent(), key)
	if err == nil {
		f.Close()
	}
	if err != nil || n != size {
		http.Error(w, "the artifact this record names is not stored", http.StatusConflict)
		return
	}
	rec.ArtifactSHA256, rec.ArtifactSize = sha, size
	if err := s.Store.putRecord(p.WriteIdent(), key, rec); err != nil {
		http.Error(w, "store failed", http.StatusInternalServerError)
		return
	}
	s.Store.SetLabel(p.Ident(), rec.Label)
	w.WriteHeader(http.StatusCreated)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
