package buildcache

import (
	"bytes"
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

	"github.com/your-moon/silo/internal/units"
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
	// OnClose gets the totals after the uploads are drained and before "close" is answered: the go command ends
	// the helper as soon as it has that answer.
	OnClose func(GoCacheProgStats)
}

// GoCacheProgStats is what one helper process did. Bytes are of the outputs, uncompressed.
type GoCacheProgStats struct {
	L1Hits    int64 // answered from Dir
	L2Hits    int64 // answered by the server
	Misses    int64
	Uploaded  int64 // actions the server has stored
	Dropped   int64 // actions not uploaded: the queue was full, the server refused or DrainWait was over
	BytesUp   int64
	BytesDown int64
}

func (s GoCacheProgStats) String() string {
	out := fmt.Sprintf("silo gocacheprog: %d local hits, %d remote hits, %d misses, %d uploaded (%s)",
		s.L1Hits, s.L2Hits, s.Misses, s.Uploaded, units.Human(s.BytesUp))
	if s.BytesDown > 0 {
		out += ", " + units.Human(s.BytesDown) + " downloaded"
	}
	if s.Dropped > 0 {
		out += fmt.Sprintf(", %d dropped", s.Dropped)
	}
	return out
}

const (
	defaultWorkers   = 16
	defaultDrainWait = 30 * time.Second
	// uploadQueue holds the puts of a large build while the workers catch up; an item is a few hundred bytes,
	// the output itself stays on disk.
	uploadQueue = 4096
)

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
	meta    goActionMeta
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
		opts.Workers = defaultWorkers
	}
	if opts.Client == nil {
		// DefaultTransport caps MaxIdleConnsPerHost at 2, which forces most workers to churn TCP
		// connections on every object. Size the pool to match Workers so keep-alive connections are reused.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = opts.Workers * 4
		tr.MaxIdleConnsPerHost = opts.Workers * 2
		tr.MaxConnsPerHost = opts.Workers * 2
		tr.IdleConnTimeout = 90 * time.Second
		opts.Client = &http.Client{Transport: tr, Timeout: 30 * time.Second}
	}
	if opts.DrainWait <= 0 {
		opts.DrainWait = defaultDrainWait
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	p := &goCacheProg{
		opts:     opts,
		enc:      json.NewEncoder(out),
		uploaded: map[string]bool{},
		uploads:  make(chan uploadItem, uploadQueue),
		sem:      make(chan struct{}, opts.Workers),
	}
	p.upCtx, p.upCancel = context.WithCancel(context.Background())
	defer p.upCancel()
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

	upCtx    context.Context // ends the uploads that are left when DrainWait is over
	upCancel context.CancelFunc

	oldServer atomic.Bool // the server has no /go/cache/action/: ask for action and output one after the other
	oldPut    atomic.Bool // the server does not take a PUT there: send output and action one after the other

	l1Hits, l2Hits, misses, uploadedN, dropped, bytesUp, bytesDown atomic.Int64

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
		if p.opts.OnClose != nil {
			defer func() { p.opts.OnClose(p.stats()) }()
		}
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
			p.upCancel() // the rest fails at once and is counted as dropped
			<-done
		}
	})
}

func (p *goCacheProg) stats() GoCacheProgStats {
	return GoCacheProgStats{L1Hits: p.l1Hits.Load(), L2Hits: p.l2Hits.Load(), Misses: p.misses.Load(), Uploaded: p.uploadedN.Load(),
		Dropped: p.dropped.Load(), BytesUp: p.bytesUp.Load(), BytesDown: p.bytesDown.Load()}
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
	if len(req.ActionID) >= 2 {
		aidHex := hex.EncodeToString(req.ActionID)
		if resp, ok := p.localGet(req.ID, aidHex); ok {
			p.l1Hits.Add(1)
			_ = p.send(resp)
			return
		}
		if p.canFetch() {
			if resp, ok := p.remoteGet(ctx, req.ID, aidHex); ok {
				p.l2Hits.Add(1)
				_ = p.send(resp)
				return
			}
		}
	}
	p.misses.Add(1)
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
	} else {
		p.bytesDown.Add(meta.Size)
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
		case p.uploads <- uploadItem{aidHex: aidHex, oidHex: oidHex, outPath: op, meta: meta, metaRaw: metaRaw}:
		default:
			// Queue full: skip remote upload rather than stalling the local Go build.
			p.dropped.Add(1)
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

// forgetUploaded is for an output the server turned out not to have any more.
func (p *goCacheProg) forgetUploaded(oidHex string) {
	p.upMu.Lock()
	delete(p.uploaded, oidHex)
	p.upMu.Unlock()
}

func (p *goCacheProg) uploadWorker() {
	defer p.upWG.Done()
	for it := range p.uploads {
		if p.upCtx.Err() != nil { // do not even compress it
			p.dropped.Add(1)
			continue
		}
		ctx, cancel := context.WithTimeout(p.upCtx, 20*time.Second)
		if p.uploadOne(ctx, it) {
			p.uploadedN.Add(1)
		} else {
			p.dropped.Add(1)
		}
		cancel()
	}
}

// uploadOne stores an action and its output with one request, or with up to three on a server that is too old.
func (p *goCacheProg) uploadOne(ctx context.Context, it uploadItem) bool {
	if !p.oldServer.Load() && !p.oldPut.Load() {
		ok, old := p.uploadAction(ctx, it)
		if !old {
			return ok
		}
		p.oldPut.Store(true)
	}
	if !p.isUploaded(it.oidHex) {
		if !p.httpHead(ctx, it.oidHex+".o") {
			if !stored(p.httpPutFile(ctx, it.oidHex+".o", it.outPath, nil)) {
				return false // never publish an action pointing to a missing output blob
			}
			p.bytesUp.Add(it.meta.Size)
		}
		p.markUploaded(it.oidHex)
	}
	return stored(p.httpPut(ctx, it.aidHex+".a", bytes.NewReader(it.metaRaw), int64(len(it.metaRaw)), nil))
}

// uploadAction is the single request; it takes a second one when the server lost an output it had. old is set
// when the server does not know the endpoint.
func (p *goCacheProg) uploadAction(ctx context.Context, it uploadItem) (ok, old bool) {
	hdr := http.Header{}
	hdr.Set(hdrOutputID, it.oidHex)
	hdr.Set(hdrOutputSize, strconv.FormatInt(it.meta.Size, 10))
	hdr.Set(hdrOutputTime, it.meta.Time.Format(time.RFC3339Nano))
	key := "action/" + it.aidHex
	unknown := func(status int) bool {
		return status == http.StatusNotFound || status == http.StatusMethodNotAllowed
	}
	if p.isUploaded(it.oidHex) {
		has := hdr.Clone()
		has.Set(hdrHasOutput, "1")
		status := p.httpPut(ctx, key, http.NoBody, 0, has)
		if status != http.StatusPreconditionFailed {
			return stored(status), unknown(status)
		}
		p.forgetUploaded(it.oidHex)
	}
	status := p.httpPutFile(ctx, key, it.outPath, hdr)
	if !stored(status) {
		return false, unknown(status)
	}
	p.markUploaded(it.oidHex)
	p.bytesUp.Add(it.meta.Size)
	return true, false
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

func stored(status int) bool { return status == http.StatusCreated || status == http.StatusOK }

// httpPut returns the status of the answer, 0 when there was none. size is -1 when it is not known.
func (p *goCacheProg) httpPut(ctx context.Context, key string, body io.Reader, size int64, hdr http.Header) int {
	req, err := p.newReq(ctx, http.MethodPut, key, body)
	if err != nil {
		return 0
	}
	req.ContentLength = size
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
	resp.Body.Close()
	return resp.StatusCode
}

const gzipBufferLimit = 4 << 20

// httpPutFile is httpPut of the file src, gzip-compressed when that makes it smaller.
func (p *goCacheProg) httpPutFile(ctx context.Context, key, src string, hdr http.Header) int {
	f, err := os.Open(src)
	if err != nil {
		return 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	size := fi.Size()
	gzHdr := hdr.Clone()
	if gzHdr == nil {
		gzHdr = http.Header{}
	}
	gzHdr.Set("Content-Encoding", "gzip")
	switch {
	case size == 0:
		return p.httpPut(ctx, key, http.NoBody, 0, hdr)
	case size > gzipBufferLimit:
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			_, err := gzipTo(pw, f)
			_ = pw.CloseWithError(err)
		}()
		return p.httpPut(ctx, key, pr, -1, gzHdr)
	case size >= gzipMinBytes:
		var buf bytes.Buffer
		if _, err := gzipTo(&buf, f); err == nil && int64(buf.Len()) < size {
			return p.httpPut(ctx, key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), gzHdr)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return 0
		}
	}
	return p.httpPut(ctx, key, f, size, hdr)
}

// GoCacheProgUsage formats a short help line for CLI usage output.
func GoCacheProgUsage() string {
	return "GOCACHEPROG=\"silo gocacheprog\" (reads SILO_URL, CI_JOB_TOKEN, SILO_GO_CACHE_DIR, SILO_GO_CACHE_READONLY, SILO_GO_CACHE_STATS)"
}
