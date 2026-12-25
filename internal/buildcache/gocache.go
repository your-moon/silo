package buildcache

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

// GoProto is the protocol name Go GOCACHEPROG entries are stored under: <action id>.a is the action's
// goActionMeta, <output id>.o the output.
const GoProto = "go"

// Headers of GET /go/cache/action/{aid}. A 404 with hdrActionMiss is this endpoint's answer; one without it
// comes from a server that does not have the endpoint.
const (
	hdrOutputID   = "X-Silo-Output-ID"
	hdrOutputSize = "X-Silo-Output-Size"
	hdrOutputTime = "X-Silo-Output-Time"
	hdrActionMiss = "X-Silo-Action-Miss"
)

// goAction answers an action lookup with the action's output in one response: what the action says is in the
// headers, the output is the body. Like every read it fails open: whatever goes wrong is a miss.
func (s *Service) goAction(w http.ResponseWriter, r *http.Request) {
	miss := func() {
		w.Header().Set(hdrActionMiss, "1")
		http.Error(w, "miss", http.StatusNotFound)
	}
	p, err := s.who(r)
	if err != nil {
		s.Store.Miss(GoProto)
		miss()
		return
	}
	nss := p.ReadIdents()
	meta, ok := s.readAction(nss, r.PathValue("aid"))
	if !ok {
		miss()
		return
	}
	b, err := s.Store.OpenBlob(nss, GoProto, meta.OutputID+".o")
	if err != nil {
		miss()
		return
	}
	defer b.Close()
	if b.Size != meta.Size {
		miss()
		return
	}
	h := w.Header()
	h.Set(hdrOutputID, meta.OutputID)
	h.Set(hdrOutputSize, strconv.FormatInt(meta.Size, 10))
	h.Set(hdrOutputTime, meta.Time.UTC().Format(time.RFC3339Nano))
	sendBlob(w, r, b, octetStream)
}

func (s *Service) readAction(nss []string, aid string) (goActionMeta, bool) {
	var meta goActionMeta
	f, _, err := s.Store.OpenFirst(nss, GoProto, aid+".a")
	if err != nil {
		return meta, false
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&meta); err != nil {
		return meta, false
	}
	// A job wrote it: only a hex id goes into a file name and a header.
	id, err := hex.DecodeString(meta.OutputID)
	return meta, err == nil && len(id) >= 2
}
