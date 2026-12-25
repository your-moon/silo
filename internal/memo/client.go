package memo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/units"
)

// How long each request may take. Vars so tests can shorten them.
var (
	lookupTimeout = 2 * time.Second
	recordTimeout = 5 * time.Second
	dialTimeout   = time.Second
	// The artifact of a step with outputs: its download, and its upload after a run.
	downloadTimeout = 60 * time.Second
	uploadTimeout   = 2 * time.Minute
)

// Options is one `silo memo` call.
type Options struct {
	Name   string // default CI_JOB_NAME
	Globs  []string
	Env    []string // names of env vars in the key
	Images []string // image references whose local digest is in the key
	Server string
	Argv   []string

	Outputs    []string // what the command makes, relative to the repository top: stored on a pass, restored on a hit
	MaxOutSize int64    // cap of the outputs, before and after compression; default DefaultMaxOut, at most MaxArtifact

	Getenv  func(string) string
	LookupE func(string) (string, bool)  // os.LookupEnv; unset is not empty
	ImageID func(string) (string, error) // local digest of an image; default: the Docker API
	Dir     string                       // where to look for the repository; default the working directory
	Now     func() time.Time
	HTTP    *http.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	// Exec runs the command and returns its exit code; default runs it with this process's stdio.
	Exec func(ctx context.Context, argv []string, in io.Reader, out, errw io.Writer) int

	top string   // the repository top, set by key
	pre *preDial // the connection dialled while the key is gathered; nil with a caller's own HTTP client
}

func (o *Options) defaults() {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.LookupE == nil {
		o.LookupE = os.LookupEnv
	}
	if o.ImageID == nil {
		o.ImageID = dockerImageID
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HTTP == nil {
		o.pre = &preDial{}
		o.HTTP = newHTTPClient(o.pre)
	}
	if o.Stdin == nil {
		o.Stdin = os.Stdin
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.Exec == nil {
		o.Exec = execCmd
	}
	if o.Dir == "" {
		o.Dir = "."
	}
	if o.Name == "" {
		o.Name = o.Getenv("CI_JOB_NAME")
	}
	if o.Server == "" {
		o.Server = o.Getenv("SILO_URL")
	}
	if o.MaxOutSize <= 0 {
		o.MaxOutSize = DefaultMaxOut
	}
	o.MaxOutSize = min(o.MaxOutSize, MaxArtifact)
}

// Run is `silo memo`: it returns the exit code the process should end with. A hit prints one line and
// returns 0 without running the command. Everything else runs the command and returns its exit code;
// only a 0 is recorded.
//
// With Outputs a hit also restores them, and one that cannot be restored is no hit: the command runs. A pass is
// recorded only once its outputs are on the server. Storing them never changes the exit code.
func Run(ctx context.Context, o Options) int {
	o.defaults()
	if len(o.Argv) == 0 {
		fmt.Fprintln(o.Stderr, "silo memo: no command (usage: silo memo [flags] -- CMD ARGS...)")
		return 2
	}
	run := func() (int, time.Duration) {
		start := o.Now()
		code := o.Exec(ctx, o.Argv, o.Stdin, o.Stdout, o.Stderr)
		return code, o.Now().Sub(start)
	}
	mode := strings.ToLower(o.Getenv("SILO_MEMO"))
	if mode == "off" {
		code, _ := run()
		return code
	}
	outs, err := CleanOutputs(o.Outputs)
	if err != nil {
		fmt.Fprintf(o.Stderr, "silo memo: --out: %v\n", err)
		return 2
	}
	o.Outputs = outs
	token := o.Getenv("CI_JOB_TOKEN")
	if o.pre != nil && o.Server != "" && token != "" && mode != "refresh" {
		o.pre.start(o.Server) // the connection is made while the key is gathered
	}
	defer o.pre.close()
	key, project, why := o.key(ctx)
	canAsk := key != "" && o.Server != "" && token != ""
	if key == "" {
		fmt.Fprintf(o.Stderr, "silo memo: running %s: no key (%s)\n", o.Name, why)
	}
	if canAsk && mode != "refresh" {
		if rec, ok := o.lookup(ctx, key, token); ok {
			restored := ""
			var err error
			if len(o.Outputs) > 0 {
				err = o.restore(ctx, key, token, rec)
				restored = ", restored " + units.Human(rec.ArtifactSize)
			}
			if err == nil {
				fmt.Fprintf(o.Stdout, "silo memo: %s passed for these exact inputs on %s at %s (job %d, %s%s); skipped\n",
					o.Name, rec.Host, rec.Time.UTC().Format("2006-01-02 15:04 UTC"), rec.JobID, dur(rec.DurationS), restored)
				return 0
			}
			fmt.Fprintf(o.Stderr, "silo memo: warning: %s passed for these exact inputs, but its outputs could not be restored: %v; running it\n", o.Name, err)
		}
	}
	o.pre.close() // the command may run for minutes: do not hold a connection for it
	code, took := run()
	if code == 0 && canAsk {
		var sha string
		var size int64
		if len(o.Outputs) > 0 {
			if sha, size, err = o.save(ctx, key, token); err != nil {
				fmt.Fprintf(o.Stderr, "silo memo: outputs not stored, so not recorded: %v\n", err)
				return code
			}
		}
		if err := o.record(ctx, key, token, project, took, sha, size); err != nil {
			fmt.Fprintf(o.Stderr, "silo memo: not recorded: %v\n", err)
		}
	}
	return code
}

// key collects the inputs and hashes them. An empty key (with the reason) means the step cannot be keyed
// and just runs: a missing image digest or an unreadable tree never turns into a guess.
//
// Git runs from $CI_PROJECT_DIR when that is certainly this work tree (no rev-parse); the git calls and the
// image lookups all run at the same time.
func (o *Options) key(ctx context.Context) (key, project, why string) {
	project = o.Getenv("CI_PROJECT_PATH")
	type imgRes struct {
		id  string
		err error
	}
	imgs := make([]chan imgRes, len(o.Images))
	for i, img := range o.Images {
		imgs[i] = make(chan imgRes, 1)
		go func() { id, err := o.ImageID(img); imgs[i] <- imgRes{id, err} }()
	}
	var files []FileID
	var err error
	if top, _, ok := CITop(o.Dir, o.Getenv("CI_PROJECT_DIR")); ok {
		o.top = top
		files, err = GatherTop(ctx, top, o.Globs)
	} else {
		files, o.top, err = Gather(ctx, o.Dir, o.Globs)
	}
	results := make([]imgRes, len(imgs)) // always drain: no goroutine outlives the call
	for i, c := range imgs {
		results[i] = <-c
	}
	if err != nil {
		return "", project, err.Error()
	}
	in := Inputs{Name: o.Name, Argv: o.Argv, Project: project, Globs: o.Globs, Files: files, Outputs: o.Outputs}
	for _, n := range o.Env {
		v, ok := o.LookupE(n)
		if !ok {
			v = "\x00unset"
		}
		in.Env = append(in.Env, KV{n, v})
	}
	for i, img := range o.Images {
		if results[i].err != nil || results[i].id == "" {
			return "", project, fmt.Sprintf("digest of image %s: %v", img, results[i].err)
		}
		in.Images = append(in.Images, KV{img, results[i].id})
	}
	return Key(in), project, ""
}

func (o *Options) url(key string) string {
	return strings.TrimRight(o.Server, "/") + "/api/v1/memo/" + key
}

func (o *Options) lookup(ctx context.Context, key, token string) (Record, bool) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url(key), nil)
	if err != nil {
		return Record{}, false
	}
	req.Header.Set("JOB-TOKEN", token)
	if id := o.Getenv("CI_PROJECT_ID"); id != "" {
		req.Header.Set(ClaimHeader, id) // lets the server answer before GitLab has verified the token
	}
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return Record{}, false
	}
	defer resp.Body.Close()
	var rec Record
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&rec) != nil {
		return Record{}, false
	}
	return rec, true
}

func (o *Options) record(ctx context.Context, key, token, project string, took time.Duration, artifactSHA string, artifactSize int64) error {
	jobID, _ := strconv.ParseInt(o.Getenv("CI_JOB_ID"), 10, 64)
	pid, _ := strconv.ParseInt(o.Getenv("CI_PROJECT_ID"), 10, 64)
	host := o.Getenv("CI_RUNNER_DESCRIPTION")
	if host == "" {
		host, _ = os.Hostname()
	}
	fields := map[string]any{"name": o.Name, "project": project, "project_id": pid, "host": host, "job_id": jobID, "duration_s": took.Seconds()}
	if artifactSHA != "" {
		fields["artifact_sha256"], fields["artifact_size"] = artifactSHA, artifactSize
	}
	body, _ := json.Marshal(fields)
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url(key), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("JOB-TOKEN", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("server answered %s", resp.Status)
	}
	return nil
}

// restore downloads the outputs of rec and puts them in place. After an error the tree is as it was.
func (o *Options) restore(ctx context.Context, key, token string, rec Record) error {
	if rec.ArtifactSHA256 == "" {
		return errors.New("the record has no artifact")
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url(key)+"/artifact", nil)
	if err != nil {
		return err
	}
	o.artifactHeaders(req, token, rec.ArtifactSHA256)
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server answered %s", resp.Status)
	}
	return UnpackOutputs(o.top, o.Outputs, resp.Body, rec.ArtifactSHA256, o.MaxOutSize)
}

// save packs the outputs and uploads them.
func (o *Options) save(ctx context.Context, key, token string) (sha string, size int64, err error) {
	tmp, sha, size, err := PackOutputs(o.top, o.Outputs, o.MaxOutSize)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, o.url(key)+"/artifact", f)
	if err != nil {
		return "", 0, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/gzip")
	o.artifactHeaders(req, token, sha)
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusCreated {
		return "", 0, fmt.Errorf("server answered %s", resp.Status)
	}
	return sha, size, nil
}

func (o *Options) artifactHeaders(req *http.Request, token, sha string) {
	req.Header.Set("JOB-TOKEN", token)
	req.Header.Set(ArtifactHeader, sha)
	if id := o.Getenv("CI_PROJECT_ID"); id != "" {
		req.Header.Set(ClaimHeader, id)
	}
}

func dur(s float64) string {
	return (time.Duration(s * float64(time.Second))).Round(time.Second).String()
}

// dockerImageID is the local image id (its content digest) from the Docker API on the unix socket.
func dockerImageID(ref string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b, err := scan.NewAPIClient(scan.SocketPath(), 2*time.Second).Get(ctx, "/images/"+ref+"/json")
	if err != nil {
		return "", err
	}
	var img struct{ ID string }
	if err := json.Unmarshal(b, &img); err != nil || img.ID == "" {
		return "", fmt.Errorf("no image id in the answer")
	}
	return img.ID, nil
}

// execCmd runs argv with the given stdio, forwards SIGINT and SIGTERM to it, and returns its exit code
// (128+signal when a signal ended it, 127 when it cannot be started).
func execCmd(ctx context.Context, argv []string, in io.Reader, out, errw io.Writer) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errw
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(errw, "silo memo: %v\n", err)
		return 127
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 1
}

// newHTTPClient is the client of a lookup and a record: no proxy (the pool server is on the LAN), no
// redirects (a redirect is never the answer), a short dial timeout, and the connection pre-dialled by pre.
func newHTTPClient(pre *preDial) *http.Client {
	d := &net.Dialer{Timeout: dialTimeout}
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return pre.dial(ctx, d, network, addr)
			},
			TLSHandshakeTimeout: 2 * time.Second,
			MaxIdleConns:        2,
			IdleConnTimeout:     time.Minute,
		},
	}
}

// preDial opens the TCP connection to the server in the background while the key is being gathered, and
// hands it to the first request. The lookup then starts with a connection already made.
type preDial struct {
	addr string
	res  chan net.Conn
	once sync.Once
}

func (p *preDial) start(server string) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), map[string]string{"https": "443"}[u.Scheme])
		if u.Scheme != "https" {
			addr = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	p.addr, p.res = addr, make(chan net.Conn, 1)
	go func() {
		c, err := (&net.Dialer{Timeout: dialTimeout}).Dial("tcp", addr)
		if err != nil {
			c = nil
		}
		p.res <- c
	}()
}

// dial returns the pre-dialled connection to the first request that wants this address, else dials.
func (p *preDial) dial(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
	if p != nil && p.res != nil && addr == p.addr {
		var take bool
		p.once.Do(func() { take = true })
		if take {
			select {
			case c := <-p.res:
				if c != nil {
					return c, nil
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return d.DialContext(ctx, network, addr)
}

// close drops a pre-dialled connection nobody took (the step had no key, or no lookup was made).
func (p *preDial) close() {
	if p == nil || p.res == nil {
		return
	}
	var fresh bool
	p.once.Do(func() { fresh = true })
	if !fresh { // a request took it
		return
	}
	go func() {
		if c := <-p.res; c != nil {
			c.Close()
		}
	}()
}
