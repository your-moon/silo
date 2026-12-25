package buildcache

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GoCacheProgOpts configures the Go GOCACHEPROG helper (silo gocacheprog).
// Every object is stored in Dir (the local L1 cache); when Server and Token are set, misses check
// <Server>/go/cache/ and puts upload asynchronously unless ReadOnly is true. All remote errors
// fail open so a Go build never fails when the pool server is unreachable.
type GoCacheProgOpts struct {
	Dir       string
	Server    string
	Token     string
	ReadOnly  bool
	Client    *http.Client
	Workers   int
	DrainWait time.Duration
	Now       func() time.Time
}

type progRequest struct {
	ID       int64  `json:"ID"`
	Command  string `json:"Command"`
	ActionID []byte `json:"ActionID,omitempty"`
	OutputID []byte `json:"OutputID,omitempty"`
	BodySize int64  `json:"BodySize,omitempty"`
}

type progResponse struct {
	ID            int64      `json:"ID"`
	Err           string     `json:"Err,omitempty"`
	KnownCommands []string   `json:"KnownCommands,omitempty"`
	Miss          bool       `json:"Miss,omitempty"`
	OutputID      []byte     `json:"OutputID,omitempty"`
	Size          int64      `json:"Size,omitempty"`
	Time          *time.Time `json:"Time,omitempty"`
	DiskPath      string     `json:"DiskPath,omitempty"`
}

type goActionMeta struct {
	OutputID string    `json:"output_id"`
	Size     int64     `json:"size"`
	Time     time.Time `json:"time"`
}

type uploadItem struct {
	aidHex  string
	oidHex  string
	outPath string
	metaRaw []byte
}

// RunGoCacheProg speaks Go 1.24+'s GOCACHEPROG JSON-lines protocol on in/out until "close" or EOF.
func RunGoCacheProg(ctx context.Context, opts GoCacheProgOpts, in io.Reader, out io.Writer) error {
	if opts.Dir == "" {
		return errors.New("cache dir is required")
	}
	absDir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return err
	}
	opts.Dir = absDir
	opts.Server = strings.TrimRight(opts.Server, "/")
	if opts.Workers <= 0 {
		opts.Workers = 8
	}
	if opts.Client == nil {
		// DefaultTransport caps MaxIdleConnsPerHost at 2, which forces 6 of 8 workers to churn TCP
		// connections on every object. Size the pool to match Workers so keep-alive connections are reused.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = opts.Workers * 4
		tr.MaxIdleConnsPerHost = opts.Workers * 2
		tr.MaxConnsPerHost = opts.Workers * 2
		tr.IdleConnTimeout = 90 * time.Second
		opts.Client = &http.Client{Transport: tr, Timeout: 30 * time.Second}
	}
	if opts.DrainWait <= 0 {
		opts.DrainWait = 15 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	p := &goCacheProg{
		opts:     opts,
		enc:      json.NewEncoder(out),
		uploaded: map[string]bool{},
		uploads:  make(chan uploadItem, 256),
		sem:      make(chan struct{}, opts.Workers),
	}
	if p.canUpload() {
		for range opts.Workers {
			p.upWG.Add(1)
			go p.uploadWorker()
		}
	}

	// Capability handshake: must be the very first JSON line on stdout.
	if err := p.send(progResponse{KnownCommands: []string{"get", "put", "close"}}); err != nil {
		p.stopUploads()
		return err
	}

	dec := json.NewDecoder(in)
	for {
		var req progRequest
		if err := dec.Decode(&req); err != nil {
			p.reqWG.Wait()
			p.stopUploads()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var body []byte
		if req.Command == "put" && req.BodySize > 0 {
			if err := dec.Decode(&body); err != nil {
				p.reqWG.Wait()
				p.stopUploads()
				return err
			}
		}
		switch req.Command {
		case "get":
			p.reqWG.Add(1)
			p.sem <- struct{}{}
			go func(r progRequest) {
				defer func() { <-p.sem; p.reqWG.Done() }()
				p.handleGet(ctx, r)
			}(req)
		case "put":
			p.reqWG.Add(1)
			p.sem <- struct{}{}
			go func(r progRequest, b []byte) {
				defer func() { <-p.sem; p.reqWG.Done() }()
				p.handlePut(r, b)
			}(req, body)
		case "close":
			p.reqWG.Wait()
			p.stopUploads()
			return p.send(progResponse{ID: req.ID})
		default:
			if err := p.send(progResponse{ID: req.ID, Err: "unknown command: " + req.Command}); err != nil {
				p.reqWG.Wait()
				p.stopUploads()
				return err
			}
		}
	}
}

type goCacheProg struct {
	opts GoCacheProgOpts

	outMu sync.Mutex
	enc   *json.Encoder

	reqWG   sync.WaitGroup
	sem     chan struct{}
	uploads chan uploadItem
	upWG    sync.WaitGroup
	upOnce  sync.Once

	oldServer atomic.Bool // the server has no /go/cache/action/: ask for action and output one after the other

	upMu     sync.Mutex
	uploaded map[string]bool // output hex IDs already confirmed on server in this process
}

func (p *goCacheProg) canFetch() bool  { return p.opts.Server != "" && p.opts.Token != "" }
func (p *goCacheProg) canUpload() bool { return p.canFetch() && !p.opts.ReadOnly }

func (p *goCacheProg) send(resp progResponse) error {
	p.outMu.Lock()
	defer p.outMu.Unlock()
	return p.enc.Encode(resp)
}

func (p *goCacheProg) stopUploads() {
	p.upOnce.Do(func() {
		close(p.uploads)
		if !p.canUpload() {
			return
		}
		done := make(chan struct{})
		go func() {
			p.upWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(p.opts.DrainWait):
		}
	})
}

func (p *goCacheProg) actionPath(aidHex string) string {
	return filepath.Join(p.opts.Dir, aidHex[:2], aidHex+".a")
}

func (p *goCacheProg) outputPath(oidHex string) string {
	return filepath.Join(p.opts.Dir, oidHex[:2], oidHex+".o")
}

func writeFileAtomic(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

func (p *goCacheProg) handleGet(ctx context.Context, req progRequest) {
	if len(req.ActionID) < 2 {
		_ = p.send(progResponse{ID: req.ID, Miss: true})
		return
	}
	aidHex := hex.EncodeToString(req.ActionID)
	if resp, ok := p.localGet(req.ID, aidHex); ok {
		_ = p.send(resp)
		return
	}
	if p.canFetch() {
		if resp, ok := p.remoteGet(ctx, req.ID, aidHex); ok {
			_ = p.send(resp)
			return
		}
	}
	_ = p.send(progResponse{ID: req.ID, Miss: true})
}

func (p *goCacheProg) localGet(id int64, aidHex string) (progResponse, bool) {
	ap := p.actionPath(aidHex)
	raw, err := os.ReadFile(ap)
	if err != nil {
		return progResponse{}, false
	}
	var meta goActionMeta
	if err := json.Unmarshal(raw, &meta); err != nil || len(meta.OutputID) < 4 {
		return progResponse{}, false
	}
	oid, err := hex.DecodeString(meta.OutputID)
	if err != nil {
		return progResponse{}, false
	}
	op := p.outputPath(meta.OutputID)
	fi, err := os.Stat(op)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != meta.Size {
		return progResponse{}, false
	}
	now := p.opts.Now()
	_ = os.Chtimes(ap, now, now)
	_ = os.Chtimes(op, now, now)
	t := meta.Time
	return progResponse{
		ID:       id,
		OutputID: oid,
		Size:     meta.Size,
		Time:     &t,
		DiskPath: op,
	}, true
}

// remoteGet asks the server for the action and its output in one request, or in two when the server is too old
// to have that endpoint.
func (p *goCacheProg) remoteGet(ctx context.Context, id int64, aidHex string) (progResponse, bool) {
	if !p.oldServer.Load() {
		resp, ok, old := p.remoteGetAction(ctx, id, aidHex)
		if !old {
			return resp, ok
		}
		p.oldServer.Store(true)
	}
	raw, ok := p.httpGetBytes(ctx, aidHex+".a")
	if !ok {
		return progResponse{}, false
	}
	var meta goActionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return progResponse{}, false
	}
	return p.finishGet(id, aidHex, meta, func(dst string) bool {
		return p.httpGetFile(ctx, meta.OutputID+".o", dst, meta.Size)
	})
}

// remoteGetAction is the single request. old is set when the server does not know the endpoint: a 404 without
// the miss header. Any other failure is a miss, asking again would only cost the build more time.
func (p *goCacheProg) remoteGetAction(ctx context.Context, id int64, aidHex string) (_ progResponse, ok, old bool) {
	req, err := p.newReq(ctx, http.MethodGet, "action/"+aidHex, nil)
	if err != nil {
		return progResponse{}, false, false
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return progResponse{}, false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
		return progResponse{}, false, resp.StatusCode == http.StatusNotFound && resp.Header.Get(hdrActionMiss) == ""
	}
	meta := goActionMeta{OutputID: resp.Header.Get(hdrOutputID)}
	if meta.Size, err = strconv.ParseInt(resp.Header.Get(hdrOutputSize), 10, 64); err != nil || meta.Size < 0 {
		return progResponse{}, false, false
	}
	if meta.Time, err = time.Parse(time.RFC3339Nano, resp.Header.Get(hdrOutputTime)); err != nil {
		return progResponse{}, false, false
	}
	fetched := false
	out, ok := p.finishGet(id, aidHex, meta, func(dst string) bool {
		fetched = true
		return saveBody(resp.Body, dst, meta.Size)
	})
	if !fetched { // the output was here already: a short rest is read so that the connection can be used again
		_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
	}
	return out, ok, false
}

// drainLimit is how much of an unwanted body is read to keep its connection, rather than opening a new one.
const drainLimit = 256 << 10

// finishGet makes the action the server told about a local one: fetch gets its output unless it is here already.
func (p *goCacheProg) finishGet(id int64, aidHex string, meta goActionMeta, fetch func(dst string) bool) (progResponse, bool) {
	oid, err := hex.DecodeString(meta.OutputID)
	if err != nil || len(oid) < 2 {
		return progResponse{}, false
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return progResponse{}, false
	}
	op := p.outputPath(meta.OutputID)
	if fi, err := os.Stat(op); err == nil && fi.Mode().IsRegular() && fi.Size() == meta.Size {
		now := p.opts.Now()
		_ = os.Chtimes(op, now, now)
	} else if !fetch(op) {
		return progResponse{}, false
	}
	_ = writeFileAtomic(p.actionPath(aidHex), raw)
	p.markUploaded(meta.OutputID)
	t := meta.Time
	return progResponse{
		ID:       id,
		OutputID: oid,
		Size:     meta.Size,
		Time:     &t,
		DiskPath: op,
	}, true
}

func (p *goCacheProg) handlePut(req progRequest, body []byte) {
	if len(req.ActionID) < 2 || len(req.OutputID) < 2 {
		_ = p.send(progResponse{ID: req.ID, Err: "missing action or output id"})
		return
	}
	aidHex := hex.EncodeToString(req.ActionID)
	oidHex := hex.EncodeToString(req.OutputID)
	op := p.outputPath(oidHex)
	if fi, err := os.Stat(op); err != nil || !fi.Mode().IsRegular() || fi.Size() != int64(len(body)) {
		if err := writeFileAtomic(op, body); err != nil {
			_ = p.send(progResponse{ID: req.ID, Err: err.Error()})
			return
		}
	}
	meta := goActionMeta{OutputID: oidHex, Size: int64(len(body)), Time: p.opts.Now().UTC()}
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		_ = p.send(progResponse{ID: req.ID, Err: err.Error()})
		return
	}
	if err := writeFileAtomic(p.actionPath(aidHex), metaRaw); err != nil {
		_ = p.send(progResponse{ID: req.ID, Err: err.Error()})
		return
	}
	if err := p.send(progResponse{ID: req.ID, DiskPath: op}); err != nil {
		return
	}
	if p.canUpload() {
		select {
		case p.uploads <- uploadItem{aidHex: aidHex, oidHex: oidHex, outPath: op, metaRaw: metaRaw}:
		default:
			// Queue full: skip remote upload rather than stalling the local Go build.
		}
	}
}

func (p *goCacheProg) isUploaded(oidHex string) bool {
	p.upMu.Lock()
	defer p.upMu.Unlock()
	return p.uploaded[oidHex]
}

func (p *goCacheProg) markUploaded(oidHex string) {
	p.upMu.Lock()
	p.uploaded[oidHex] = true
	p.upMu.Unlock()
}

func (p *goCacheProg) uploadWorker() {
	defer p.upWG.Done()
	for it := range p.uploads {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		p.uploadOne(ctx, it)
		cancel()
	}
}

func (p *goCacheProg) uploadOne(ctx context.Context, it uploadItem) {
	if !p.isUploaded(it.oidHex) {
		if !p.httpHead(ctx, it.oidHex+".o") {
			if !p.httpPutFile(ctx, it.oidHex+".o", it.outPath) {
				return // never publish an action pointing to a missing output blob
			}
		}
		p.markUploaded(it.oidHex)
	}
	_ = p.httpPutBytes(ctx, it.aidHex+".a", it.metaRaw)
}

func (p *goCacheProg) newReq(ctx context.Context, method, key string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.opts.Server+"/go/cache/"+key, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("JOB-TOKEN", p.opts.Token)
	return req, nil
}

func (p *goCacheProg) httpHead(ctx context.Context, key string) bool {
	req, err := p.newReq(ctx, http.MethodHead, key, nil)
	if err != nil {
		return false
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (p *goCacheProg) httpGetBytes(ctx context.Context, key string) ([]byte, bool) {
	req, err := p.newReq(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, false
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, err == nil
}

func (p *goCacheProg) httpGetFile(ctx context.Context, key, dst string, wantSize int64) bool {
	req, err := p.newReq(ctx, http.MethodGet, key, nil)
	if err != nil {
		return false
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	return saveBody(resp.Body, dst, wantSize)
}

// saveBody writes body to dst, whole or not at all; a body of another size than wantSize is refused.
func saveBody(body io.Reader, dst string, wantSize int64) bool {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return false
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	n, err := io.Copy(tmp, body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil || n != wantSize {
		return false
	}
	return os.Rename(tmpPath, dst) == nil
}

func (p *goCacheProg) httpPutBytes(ctx context.Context, key string, data []byte) bool {
	req, err := p.newReq(ctx, http.MethodPut, key, bytes.NewReader(data))
	if err != nil {
		return false
	}
	req.ContentLength = int64(len(data))
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK
}

const gzipBufferLimit = 4 << 20

func (p *goCacheProg) httpPutFile(ctx context.Context, key, src string) bool {
	f, err := os.Open(src)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	size := fi.Size()
	var (
		body      io.Reader = f
		bodyLen   int64     = size
		gzipped   bool
		pipeClose func()
	)
	switch {
	case size >= gzipMinBytes && size <= gzipBufferLimit:
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err == nil {
			_, cErr := io.Copy(gz, f)
			if cErr == nil && gz.Close() == nil && int64(buf.Len()) < size {
				body = bytes.NewReader(buf.Bytes())
				bodyLen = int64(buf.Len())
				gzipped = true
			} else if _, serr := f.Seek(0, io.SeekStart); serr != nil {
				return false
			}
		}
	case size > gzipBufferLimit:
		pr, pw := io.Pipe()
		go func() {
			gz, err := gzip.NewWriterLevel(pw, gzip.BestSpeed)
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			_, err = io.Copy(gz, f)
			if cerr := gz.Close(); err == nil {
				err = cerr
			}
			_ = pw.CloseWithError(err)
		}()
		body = pr
		bodyLen = -1
		gzipped = true
		pipeClose = func() { _ = pr.Close() }
	}
	if pipeClose != nil {
		defer pipeClose()
	}
	req, err := p.newReq(ctx, http.MethodPut, key, body)
	if err != nil {
		return false
	}
	if bodyLen >= 0 {
		req.ContentLength = bodyLen
	}
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK
}

// GoCacheProgUsage formats a short help line for CLI usage output.
func GoCacheProgUsage() string {
	return fmt.Sprintf("GOCACHEPROG=\"silo gocacheprog\" (reads SILO_URL, CI_JOB_TOKEN, SILO_GO_CACHE_DIR, SILO_GO_CACHE_READONLY)")
}
