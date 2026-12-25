package pool

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	maxEventStreams = 64 // each holds a connection for as long as somebody looks at a page
	eventsEvery     = time.Second
	eventsKeepalive = 20 * time.Second
	eventsWriteTime = 10 * time.Second // for one event: a reader that takes none is gone
)

// stamp changes with everything the pages show that a host or GitLab reported: gen with every snapshot and pulse,
// waiting with every round of questions about waiting jobs, gitlab when a round about pipelines learned something. They
// are sent apart so that a page asks again only for what they can have changed.
type stamp struct {
	gen     uint64
	waiting int64 // unix milliseconds
	gitlab  uint64
}

func (s *Server) stamp() stamp {
	st := stamp{gen: s.gen.Load(), gitlab: s.GitLab.Rev()}
	if q, _ := s.GitLab.Waiting(); !q.Heard.IsZero() {
		st.waiting = q.Heard.UnixMilli()
	}
	return st
}

// events tells open pages that there is something new to ask for. It says that, never what, so there is nothing in
// it that ui_projects would have to hide.
type events struct {
	now              func() stamp
	every, keepalive time.Duration
	slots            chan struct{}

	once sync.Once
	down chan struct{} // closed when the HTTP server stops, which waits for open requests
}

func newEvents(now func() stamp) *events {
	return &events{now: now, every: eventsEvery, keepalive: eventsKeepalive, slots: make(chan struct{}, maxEventStreams), down: make(chan struct{})}
}

func (e *events) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	default:
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many open pages", http.StatusServiceUnavailable) // they ask every 15 s instead
		return
	}
	if srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server); ok {
		e.once.Do(func() { srv.RegisterOnShutdown(func() { close(e.down) }) })
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx would hold the events back
	if r.Method == http.MethodHead {
		return
	}
	// The read deadline goes too: net/http reads ahead to notice a client that left, and takes a read that ran out of
	// time for one.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	send := func(text string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(eventsWriteTime))
		if _, err := fmt.Fprint(w, text); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	event := func(name string, st stamp) bool {
		return send(fmt.Sprintf("event: %s\ndata: {\"gen\":%d,\"waiting\":%d,\"gitlab\":%d}\n\n", name, st.gen, st.waiting, st.gitlab))
	}
	last := e.now()
	if !event("tick", last) {
		return
	}
	poll, quiet := time.NewTicker(e.every), time.NewTicker(e.keepalive)
	defer poll.Stop()
	defer quiet.Stop()
	for {
		ok := true
		select {
		case <-r.Context().Done():
			return
		case <-e.down:
			return
		case <-poll.C:
			if st := e.now(); st != last {
				last = st
				ok = event("update", st)
			}
		case <-quiet.C:
			ok = send(": keepalive\n\n")
		}
		if !ok {
			return
		}
	}
}
