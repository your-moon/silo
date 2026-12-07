package push

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

var base = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func mins(ns ...int) []time.Time {
	var out []time.Time
	for _, n := range ns {
		out = append(out, base.Add(time.Duration(n)*time.Minute))
	}
	return out
}

func TestPending(t *testing.T) {
	cases := []struct {
		name   string
		times  []time.Time
		pushed time.Time
		max    int
		want   []time.Time
	}{
		{"nothing stored", nil, base, 200, nil},
		{"up to date", mins(0, 10, 20), base.Add(20 * time.Minute), 200, nil},
		{"missing ones oldest first", mins(0, 10, 20, 30), base.Add(10 * time.Minute), 200, mins(20, 30)},
		{"capped to the oldest max", mins(10, 20, 30, 40, 50), base, 2, mins(10, 20)},
		{"no record: only the newest", mins(0, 10, 20), time.Time{}, 200, mins(20)},
		{"marker between files", mins(0, 10, 20), base.Add(5 * time.Minute), 200, mins(10, 20)},
	}
	for _, c := range cases {
		got := Pending(c.times, c.pushed, c.max)
		if len(got) != len(c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if !got[i].Equal(c.want[i]) {
				t.Errorf("%s: got %v want %v", c.name, got, c.want)
			}
		}
	}
	if MaxBacklog != 200 {
		t.Errorf("MaxBacklog = %d, the brief says 200 per run", MaxBacklog)
	}
}

type fakeServer struct {
	mu      sync.Mutex
	got     []time.Time
	replays []bool
	fail    func(t time.Time) int // status to answer, 0 = 201
	ts      *httptest.Server
}

func newFake(fail func(time.Time) int) *fakeServer {
	f := &fakeServer{fail: fail}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s scan.Snapshot
		json.NewDecoder(r.Body).Decode(&s)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail != nil {
			if code := f.fail(s.Time); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		f.got = append(f.got, s.Time)
		f.replays = append(f.replays, r.Header.Get(ReplayHeader) != "")
		w.WriteHeader(201)
	}))
	return f
}

func store(t *testing.T, ns ...int) state.Store {
	st := state.Store{Dir: t.TempDir()}
	for _, ts := range mins(ns...) {
		if err := st.Save(&scan.Snapshot{SchemaVersion: 1, Host: "h", Time: ts}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestBacklogSendsMissingOldestFirstAndMarksReplays(t *testing.T) {
	f := newFake(nil)
	defer f.ts.Close()
	st := store(t, 40, 10, 30, 20, 0) // saved out of order
	st.SetPushed(base.Add(10 * time.Minute))
	c := &Client{URL: f.ts.URL, Token: "t", Sleep: func(time.Duration) {}}
	res, err := Backlog(context.Background(), c, st, MaxBacklog)
	if err != nil || res.Sent != 3 || res.Left != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	want := mins(20, 30, 40)
	for i := range want {
		if !f.got[i].Equal(want[i]) {
			t.Fatalf("order %v want %v", f.got, want)
		}
	}
	if f.replays[0] != true || f.replays[1] != true || f.replays[2] != false {
		t.Errorf("replay flags %v: the newest is live, the rest are backlog", f.replays)
	}
	if !st.Pushed().Equal(base.Add(40 * time.Minute)) {
		t.Errorf("marker %v", st.Pushed())
	}
	if res, err := Backlog(context.Background(), c, st, MaxBacklog); err != nil || res.Sent != 0 {
		t.Errorf("nothing left to send: %+v %v", res, err)
	}
}

func TestBacklogStopsAtFailureKeepsMarkerAndResumes(t *testing.T) {
	down := true
	f := newFake(func(ts time.Time) int {
		if down && ts.Equal(base.Add(30*time.Minute)) {
			return 503
		}
		return 0
	})
	defer f.ts.Close()
	st := store(t, 0, 10, 20, 30, 40)
	st.SetPushed(base.Add(-time.Minute))
	c := &Client{URL: f.ts.URL, Token: "t", Sleep: func(time.Duration) {}}
	res, err := Backlog(context.Background(), c, st, MaxBacklog)
	if err == nil || res.Sent != 3 || res.Left != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if !st.Pushed().Equal(base.Add(20 * time.Minute)) {
		t.Fatalf("marker %v moved past the failure", st.Pushed())
	}
	if len(st.Times()) != 5 {
		t.Fatal("local snapshots were touched")
	}
	down = false
	f.got = nil
	res, err = Backlog(context.Background(), c, st, MaxBacklog)
	if err != nil || res.Sent != 2 || !f.got[0].Equal(base.Add(30*time.Minute)) {
		t.Fatalf("resume: %+v %v %v", res, err, f.got)
	}
}

func TestBacklogCapPerRunAndMalformedSnapshotDoesNotBlock(t *testing.T) {
	f := newFake(func(ts time.Time) int {
		if ts.Equal(base.Add(10 * time.Minute)) {
			return 422
		}
		return 0
	})
	defer f.ts.Close()
	st := store(t, 0, 10, 20, 30, 40, 50)
	st.SetPushed(base.Add(-time.Minute))
	c := &Client{URL: f.ts.URL, Token: "t", Sleep: func(time.Duration) {}}
	res, err := Backlog(context.Background(), c, st, 3)
	if err != nil || res.Sent != 2 || len(res.Skipped) != 1 || res.Left != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = Backlog(context.Background(), c, st, 3)
	if err != nil || res.Sent != 3 || res.Left != 0 {
		t.Fatalf("second run %+v %v", res, err)
	}
}

func TestBacklogAuthFailureIsNotSkipped(t *testing.T) {
	f := newFake(func(time.Time) int { return 401 })
	defer f.ts.Close()
	st := store(t, 0, 10)
	st.SetPushed(base.Add(-time.Minute))
	c := &Client{URL: f.ts.URL, Token: "bad", Sleep: func(time.Duration) {}}
	res, err := Backlog(context.Background(), c, st, MaxBacklog)
	if err == nil || res.Sent != 0 || !st.Pushed().Equal(base.Add(-time.Minute)) {
		t.Fatalf("%+v %v marker %v", res, err, st.Pushed())
	}
}

func TestBacklogRecordsEachArrivalSoARetryDoesNotResend(t *testing.T) {
	f := newFake(nil)
	defer f.ts.Close()
	st := store(t, 0, 10, 20)
	st.SetPushed(base.Add(-time.Minute))
	c := &Client{URL: f.ts.URL, Token: "t", Sleep: func(time.Duration) {}}
	Backlog(context.Background(), c, st, 2)
	if !st.Pushed().Equal(base.Add(10 * time.Minute)) {
		t.Fatalf("marker %v after two sends", st.Pushed())
	}
	f.got = nil
	Backlog(context.Background(), c, st, MaxBacklog)
	if len(f.got) != 1 || !f.got[0].Equal(base.Add(20*time.Minute)) {
		t.Fatalf("second run sent %v, want only the last", f.got)
	}
}
