package buildcache

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

// GoProto is the protocol name Go GOCACHEPROG entries are stored under: <action id>.a is the action's
// goActionMeta, <output id>.o the output.
const GoProto = "go"

// Headers of /go/cache/action/{aid}, in the answer to a GET and in a PUT. A 404 with hdrActionMiss is this
// endpoint's answer; one without it comes from a server that does not have the endpoint. hdrHasOutput: 1 on a
// PUT says that the body is left out because the server has the output already.
const (
	hdrOutputID   = "X-Silo-Output-ID"
	hdrOutputSize = "X-Silo-Output-Size"
	hdrOutputTime = "X-Silo-Output-Time"
	hdrActionMiss = "X-Silo-Action-Miss"
	hdrHasOutput  = "X-Silo-Has-Output"
)

// goAction answers an action lookup with the action's output in one response: what the action says is in the
// headers, the output is the body. Like every read it fails open: whatever goes wrong is a miss. It counts as one
// lookup, though it reads two entries.
func (s *Service) goAction(w http.ResponseWriter, r *http.Request) {
	var nss []string
	p, err := s.who(r)
	if err == nil {
		nss = p.ReadIdents()
	}
	meta, b, ok := s.openAction(nss, r.PathValue("aid"))
	s.Store.lookup(nss, GoProto, ok)
	if !ok {
		w.Header().Set(hdrActionMiss, "1")
		http.Error(w, "miss", http.StatusNotFound)
		return
	}
	defer b.Close()
	h := w.Header()
	h.Set(hdrOutputID, meta.OutputID)
	h.Set(hdrOutputSize, strconv.FormatInt(meta.Size, 10))
	h.Set(hdrOutputTime, meta.Time.UTC().Format(time.RFC3339Nano))
	sendBlob(w, r, b, octetStream)
}

// openAction finds an action and opens its output, without counting.
func (s *Service) openAction(nss []string, aid string) (goActionMeta, *Blob, bool) {
	meta, ok := s.readAction(nss, aid)
	if !ok {
		return meta, nil, false
	}
	b, err := s.Store.openTouch(nss, GoProto, meta.OutputID+".o")
	if err != nil {
		return meta, nil, false
	}
	if b.Size != meta.Size {
		b.Close()
		return meta, nil, false
	}
	return meta, b, true
}

func (s *Service) readAction(nss []string, aid string) (goActionMeta, bool) {
	var meta goActionMeta
	b, err := s.Store.openTouch(nss, GoProto, aid+".a")
	if err != nil {
		return meta, false
	}
	defer b.Close()
	f, err := b.Reader()
	if err != nil {
		return meta, false
	}
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&meta); err != nil {
		return meta, false
	}
	// A job wrote it: only a hex id goes into a file name and a header.
	return meta, validOutputID(meta.OutputID)
}

func validOutputID(id string) bool {
	b, err := hex.DecodeString(id)
	return err == nil && len(b) >= 2
}

var (
	errNoOutput    = errors.New("the output is not here: send it")
	errOutputSize  = errors.New("the body has another size than " + hdrOutputSize + " says")
	errOtherOutput = errors.New("an output with this id and another size is here: send " + hdrOutputSize + " to replace it")
)

// goPutAction stores an action and its output, the body, in one request. An output the caller can read already,
// its own or the default branch's, is not stored again; with hdrHasOutput the caller does not even send it, and a
// 412 asks for it after all. The action is written last, so it never points to an output that is not there.
func (s *Service) goPutAction(w http.ResponseWriter, r *http.Request) {
	p, ok := s.whoWrites(w, r)
	if !ok {
		return
	}
	bad := func(what string) { http.Error(w, "bad "+what, http.StatusBadRequest) }
	key := r.PathValue("aid") + ".a"
	if !ValidKey(key) {
		bad("action id")
		return
	}
	meta := goActionMeta{OutputID: r.Header.Get(hdrOutputID), Size: -1}
	if !validOutputID(meta.OutputID) || !ValidKey(meta.OutputID+".o") {
		bad(hdrOutputID)
		return
	}
	var err error
	if meta.Time, err = time.Parse(time.RFC3339Nano, r.Header.Get(hdrOutputTime)); err != nil {
		bad(hdrOutputTime)
		return
	}
	if v := r.Header.Get(hdrOutputSize); v != "" {
		if meta.Size, err = strconv.ParseInt(v, 10, 64); err != nil || meta.Size < 0 {
			bad(hdrOutputSize)
			return
		}
	}
	isGzip := false
	if r.Header.Get(hdrHasOutput) == "1" {
		meta.Size, err = s.haveOutput(p.ReadIdents(), meta)
	} else {
		var body io.Reader
		var size int64
		if body, size, isGzip, err = requestBody(r); err != nil {
			bad("gzip body")
			return
		}
		if meta.Size < 0 {
			meta.Size = size
		}
		meta.Size, err = s.storeOutput(p.ReadIdents(), p.WriteIdent(), meta, body)
	}
	switch {
	case errors.Is(err, errNoOutput):
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
		return
	case errors.Is(err, errOutputSize):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, errOtherOutput):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		storeError(w, err, isGzip)
		return
	}
	raw, err := json.Marshal(meta)
	if err == nil {
		err = s.Store.Put(p.WriteIdent(), GoProto, key, bytes.NewReader(raw), int64(len(raw)))
	}
	if err != nil {
		storeError(w, err, false)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// haveOutput returns the size of meta's output when nss has it, in the size meta says if it says one. It touches
// the entry: an action that needs it is about to be written, so eviction must not take it as unused.
func (s *Service) haveOutput(nss []string, meta goActionMeta) (int64, error) {
	b, err := s.Store.openTouch(nss, GoProto, meta.OutputID+".o")
	if err != nil {
		return 0, errNoOutput
	}
	defer b.Close()
	if meta.Size >= 0 && b.Size != meta.Size {
		return 0, errNoOutput
	}
	return b.Size, nil
}

// storeOutput stores body as meta's output, or only reads it when nss has that already, and returns its size.
func (s *Service) storeOutput(nss []string, ns string, meta goActionMeta, body io.Reader) (int64, error) {
	have, err := s.haveOutput(nss, meta)
	if err != nil {
		n := &countReader{r: body}
		err := s.Store.Put(ns, GoProto, meta.OutputID+".o", n, meta.Size)
		if errors.Is(err, io.ErrUnexpectedEOF) && meta.Size >= 0 && n.n != meta.Size {
			err = errOutputSize
		}
		return n.n, err
	}
	n, err := io.Copy(io.Discard, io.LimitReader(body, s.Store.MaxEntry+1))
	switch {
	case err != nil:
		return 0, err
	case n > s.Store.MaxEntry:
		s.Store.counter(ns, GoProto).rejected.Add(1)
		return 0, ErrTooLarge
	case n != have && meta.Size >= 0:
		return 0, errOutputSize
	case n != have:
		return 0, errOtherOutput
	}
	return n, nil
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
