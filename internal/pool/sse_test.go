package pool

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// serve is a server that closes after the streams of the test: it waits for open requests.
func serve(t *testing.T, h http.Handler) *httptest.Server {
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

// listen opens the event stream and returns its lines; it ends with the test.
func listen(t *testing.T, url string) (*http.Response, <-chan string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	lines := make(chan string, 100)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}
	}()
	return resp, lines
}

func next(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		if !ok {
			t.Fatal("the stream ended")
		}
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("nothing came")
	}
	return ""
}

func TestAPushedSnapshotReachesOpenPagesAtOnce(t *testing.T) {
	_, ts := newServer(t)
	resp, lines := listen(t, ts.URL+"/api/v1/ui/events")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%s %v", resp.Status, resp.Header)
	}
	if a, b := next(t, lines), next(t, lines); a != "event: tick" || b != `data: {"gen":0,"waiting":0,"gitlab":0}` {
		t.Fatalf("where things stand comes first: %q %q", a, b)
	}
	post(t, ts, "Bearer s3cret", snapJSON("ci-1", time.Minute, nil))
	if a, b := next(t, lines), next(t, lines); a != "event: update" || b != `data: {"gen":1,"waiting":0,"gitlab":0}` {
		t.Errorf("%q %q", a, b)
	}
	select {
	case l := <-lines:
		t.Errorf("nothing changed since, yet: %q", l)
	case <-time.After(1200 * time.Millisecond):
	}
}

// What GitLab told about pipelines is counted apart from what hosts report.
func TestNewsFromGitLabReachesOpenPages(t *testing.T) {
	srv, _ := withJobs(t, 2)
	ts := serve(t, srv.Handler())
	_, lines := listen(t, ts.URL+"/api/v1/ui/events")
	if a, b := next(t, lines), next(t, lines); a != "event: tick" || b != `data: {"gen":1,"waiting":0,"gitlab":0}` {
		t.Fatalf("%q %q", a, b)
	}
	if err := srv.GitLab.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a, b := next(t, lines), next(t, lines); a != "event: update" || b != `data: {"gen":1,"waiting":0,"gitlab":1}` {
		t.Errorf("%q %q", a, b)
	}
}

func TestAQuietStreamIsKeptOpen(t *testing.T) {
	e := newEvents(func() stamp { return stamp{} })
	e.keepalive = 20 * time.Millisecond
	ts := serve(t, e)
	_, lines := listen(t, ts.URL)
	next(t, lines)
	next(t, lines)
	if l := next(t, lines); l != ": keepalive" {
		t.Errorf("%q", l)
	}
}

func TestEventStreamsAreCountedAndGivenBack(t *testing.T) {
	e := newEvents(func() stamp { return stamp{} })
	e.slots = make(chan struct{}, 1)
	ts := serve(t, e)
	first, lines := listen(t, ts.URL)
	next(t, lines)
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("one more than there is room for: %s", resp.Status)
	}
	first.Body.Close()
	for end := time.Now().Add(5 * time.Second); len(e.slots) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a page that was closed still holds its place")
		}
	}
	if cap(newEvents(nil).slots) != 64 {
		t.Error("the server's own limit")
	}
}

// Every request gets a deadline when it comes in; this one has to outlive it, on the reading side as well.
func TestTheStreamOutlivesTheRequestDeadline(t *testing.T) {
	e := newEvents(func() stamp { return stamp{} })
	e.keepalive = 300 * time.Millisecond
	ts := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_ = rc.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		e.ServeHTTP(w, r)
	}))
	_, lines := listen(t, ts.URL)
	for range 4 { // the tick and two keepalives
		next(t, lines)
	}
}

// An open page must not hold the server up when it stops.
func TestOpenStreamsEndWhenTheServerStops(t *testing.T) {
	s, _ := newServer(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: withDeadlines(s.Handler())}
	go srv.Serve(l)
	_, lines := listen(t, "http://"+l.Addr().String()+"/api/v1/ui/events")
	next(t, lines)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

func TestAHeadRequestDoesNotWaitForEvents(t *testing.T) {
	_, ts := newServer(t)
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Head(ts.URL + "/api/v1/ui/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Errorf("%v", resp.Header)
	}
}
