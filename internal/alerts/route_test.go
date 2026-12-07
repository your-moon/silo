package alerts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func al(host, key, level string) Alert {
	return Alert{Host: host, Key: host + "/" + key, Level: level, Message: key + " on " + host}
}

func fire(groups []string, as ...Alert) []Firing {
	var out []Firing
	for _, a := range as {
		out = append(out, Firing{a, groups})
	}
	return out
}

func TestRouteMatching(t *testing.T) {
	a := al("ci-1", "disk-crit:/", Crit)
	cases := []struct {
		name   string
		m      Match
		groups []string
		want   bool
	}{
		{"empty matches all", Match{}, nil, true},
		{"host", Match{Host: "ci-1"}, nil, true},
		{"other host", Match{Host: "ci-2"}, nil, false},
		{"level", Match{Level: Crit}, nil, true},
		{"other level", Match{Level: Warn}, nil, false},
		{"group", Match{Group: "ci"}, []string{"x", "ci"}, true},
		{"not in group", Match{Group: "ci"}, []string{"x"}, false},
		{"all must hold", Match{Group: "ci", Level: Warn}, []string{"ci"}, false},
		{"all hold", Match{Group: "ci", Host: "ci-1", Level: Crit}, []string{"ci"}, true},
	}
	for _, c := range cases {
		if got := (Route{Match: c.m, Webhook: "http://x"}).Matches(a, c.groups); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestRouteValidate(t *testing.T) {
	for _, bad := range []Route{{Webhook: ""}, {Webhook: "ftp://x/y"}, {Webhook: "x"}, {Webhook: "http://x", Match: Match{Level: "info"}}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if err := (Route{Webhook: "https://hooks.example/T0/secret", Match: Match{Level: Crit}}).Validate(); err != nil {
		t.Error(err)
	}
	if got := Redact("https://hooks.example/T0/secret?x=1"); got != "https://hooks.example" {
		t.Errorf("redact leaked: %s", got)
	}
}

// step runs one round of Diff and records every delivery as sent or failed.
func step(st State, routes []Route, firing []Firing, fail bool) ([]Delivery, State) {
	out, next := Diff(routes, firing, st)
	if fail {
		return out, next
	}
	for _, d := range out {
		if d.Event == EventFiring {
			e := next[d.Webhook][d.Alert.Key]
			e.Delivered = true
			next[d.Webhook][d.Alert.Key] = e
		} else {
			delete(next[d.Webhook], d.Alert.Key)
		}
	}
	return out, next
}

func kinds(ds []Delivery) string {
	var p []string
	for _, d := range ds {
		p = append(p, d.Event+":"+d.Alert.Key)
	}
	return strings.Join(p, ",")
}

func TestDiffSendsOnceResolvesAndFiresAgainAfterClearing(t *testing.T) {
	routes := []Route{{Webhook: "http://hook/a"}}
	crit := al("h1", "disk-crit:/", Crit)
	st := State{}
	var ds []Delivery

	ds, st = step(st, routes, fire(nil, crit), false)
	if kinds(ds) != "firing:h1/disk-crit:/" {
		t.Fatalf("first: %s", kinds(ds))
	}
	for i := 0; i < 3; i++ { // it keeps firing: nothing more
		if ds, st = step(st, routes, fire(nil, crit), false); len(ds) != 0 {
			t.Fatalf("repeat %d sent %s", i, kinds(ds))
		}
	}
	if ds, st = step(st, routes, nil, false); kinds(ds) != "resolved:h1/disk-crit:/" {
		t.Fatalf("clear: %s", kinds(ds))
	}
	if ds, st = step(st, routes, nil, false); len(ds) != 0 {
		t.Fatalf("resolved twice: %s", kinds(ds))
	}
	if ds, st = step(st, routes, fire(nil, crit), false); kinds(ds) != "firing:h1/disk-crit:/" {
		t.Fatalf("came back: %s", kinds(ds))
	}
}

func TestDiffFailedDeliveryIsDecidedAgain(t *testing.T) {
	routes := []Route{{Webhook: "http://hook/a"}}
	a := al("h1", "stale", Warn)
	st := State{}
	ds, st := step(st, routes, fire(nil, a), true) // POST failed
	if len(ds) != 1 {
		t.Fatal(kinds(ds))
	}
	if ds, st = step(st, routes, fire(nil, a), false); len(ds) != 1 || ds[0].Event != EventFiring {
		t.Fatalf("not retried: %s", kinds(ds))
	}
	// resolved POST fails: resolved is retried, not forgotten
	if ds, st = step(st, routes, nil, true); kinds(ds) != "resolved:h1/stale" {
		t.Fatal(kinds(ds))
	}
	if ds, st = step(st, routes, nil, false); kinds(ds) != "resolved:h1/stale" {
		t.Fatalf("resolved not retried: %s", kinds(ds))
	}
	if ds, _ = step(st, routes, nil, false); len(ds) != 0 {
		t.Fatal(kinds(ds))
	}
}

func TestDiffNeverDeliveredThenClearedIsSilent(t *testing.T) {
	routes := []Route{{Webhook: "http://hook/a"}}
	a := al("h1", "partial", Warn)
	_, st := step(State{}, routes, fire(nil, a), true) // never got through
	ds, st := step(st, routes, nil, false)
	if len(ds) != 0 || len(st["http://hook/a"]) != 0 {
		t.Fatalf("resolved an alert nobody was told about: %s %v", kinds(ds), st)
	}
}

func TestDiffRoutesSplitByMatchAndSharedWebhookSendsOnce(t *testing.T) {
	routes := []Route{
		{Match: Match{Level: Crit}, Webhook: "http://hook/pager"},
		{Match: Match{Group: "ci"}, Webhook: "http://hook/chat"},
		{Match: Match{Host: "ci-1"}, Webhook: "http://hook/chat"}, // same webhook, also matches
	}
	crit, warn := al("ci-1", "disk-crit:/", Crit), al("ci-1", "stale", Warn)
	ds, _ := step(State{}, routes, fire([]string{"ci"}, crit, warn), false)
	got := kinds(ds)
	want := "firing:ci-1/disk-crit:/,firing:ci-1/stale" // chat gets both once; pager only the crit (sorted by webhook)
	var chat, pager []string
	for _, d := range ds {
		if d.Webhook == "http://hook/chat" {
			chat = append(chat, d.Alert.Key)
		} else {
			pager = append(pager, d.Alert.Key)
		}
	}
	if len(chat) != 2 || len(pager) != 1 || pager[0] != "ci-1/disk-crit:/" {
		t.Fatalf("chat %v pager %v (%s) want %s", chat, pager, got, want)
	}
	// no route configured: nothing is sent
	if ds, _ := step(State{}, nil, fire(nil, crit), false); len(ds) != 0 {
		t.Fatalf("sent with no route: %s", kinds(ds))
	}
}

func TestDiffRemovedRouteDropsItsStateWithoutMessages(t *testing.T) {
	r := []Route{{Webhook: "http://hook/a"}}
	a := al("h1", "stale", Warn)
	_, st := step(State{}, r, fire(nil, a), false)
	ds, st := step(st, nil, fire(nil, a), false)
	if len(ds) != 0 || len(st) != 0 {
		t.Fatalf("%s %v", kinds(ds), st)
	}
}

type hook struct {
	mu   sync.Mutex
	got  []wirePayload
	code int
	hits int
	ts   *httptest.Server
}

func newHook() *hook {
	h := &hook{}
	h.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.hits++
		if h.code != 0 {
			w.WriteHeader(h.code)
			return
		}
		var p wirePayload
		json.NewDecoder(r.Body).Decode(&p)
		h.got = append(h.got, p)
		w.WriteHeader(200)
	}))
	return h
}

func (h *hook) events() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var p []string
	for _, g := range h.got {
		p = append(p, g.Event+":"+g.Key)
	}
	return strings.Join(p, ",")
}

func TestDispatcherEndToEnd(t *testing.T) {
	h := newHook()
	defer h.ts.Close()
	clock := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var firing []Firing
	d := NewDispatcher(t.TempDir())
	d.Routes = func() []Route { return []Route{{Webhook: h.ts.URL + "/secret-token"}} }
	d.Firing = func() []Firing { return firing }
	d.Now = func() time.Time { return clock }
	d.Sleep = func(time.Duration) {}
	ctx := context.Background()

	a := al("h1", "disk-crit:/", Crit)
	firing = fire(nil, a)
	d.Round(ctx)
	d.Round(ctx)
	d.Round(ctx)
	if got := h.events(); got != "firing:h1/disk-crit:/" {
		t.Fatalf("%s", got)
	}
	firing = nil
	d.Round(ctx)
	d.Round(ctx)
	firing = fire(nil, a)
	d.Round(ctx)
	if got := h.events(); got != "firing:h1/disk-crit:/,resolved:h1/disk-crit:/,firing:h1/disk-crit:/" {
		t.Fatalf("%s", got)
	}
	// a new Dispatcher on the same directory (server restart) does not send again
	d2 := NewDispatcher(d.Dir)
	d2.Routes, d2.Firing, d2.Now, d2.Sleep = d.Routes, d.Firing, d.Now, d.Sleep
	d2.Round(ctx)
	if n := len(h.got); n != 3 {
		t.Fatalf("restart re-sent: %d messages", n)
	}
	if p := h.got[0]; p.Host != "h1" || p.Level != Crit || p.Text == "" || p.Time.IsZero() {
		t.Errorf("payload %+v", p)
	}
}

func TestDispatcherRetriesThenShowsFailureAndRecovers(t *testing.T) {
	h := newHook()
	defer h.ts.Close()
	h.code = 503
	clock := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	d := NewDispatcher(t.TempDir())
	url := h.ts.URL + "/hooks/secret-token"
	d.Routes = func() []Route { return []Route{{Webhook: url}} }
	firing := fire(nil, al("h1", "stale", Warn), al("h2", "stale", Warn))
	d.Firing = func() []Firing { return firing }
	d.Now = func() time.Time { return clock }
	d.Sleep = func(x time.Duration) { sleeps = append(sleeps, x) }
	ctx := context.Background()

	d.Round(ctx)
	if h.hits != 1+WebhookRetries {
		t.Fatalf("%d attempts, want 1+%d for the first alert, and the second not tried this round", h.hits, WebhookRetries)
	}
	if len(sleeps) != 3 || sleeps[0] != time.Second || sleeps[2] != 9*time.Second {
		t.Errorf("backoff %v", sleeps)
	}
	fs := d.Failures()
	if len(fs) != 1 || fs[0].Pending != 2 || strings.Contains(fs[0].Webhook+fs[0].Error, "secret-token") {
		t.Fatalf("failures %+v (must show the failure, never the secret)", fs)
	}
	d.Round(ctx) // cooling down: not hammered
	if h.hits != 1+WebhookRetries {
		t.Errorf("retried during cool-down: %d hits", h.hits)
	}
	clock = clock.Add(CoolDown + time.Second)
	h.mu.Lock()
	h.code = 0
	h.mu.Unlock()
	d.Round(ctx)
	if len(d.Failures()) != 0 || !strings.Contains(h.events(), "firing:h1/stale") || !strings.Contains(h.events(), "firing:h2/stale") {
		t.Fatalf("not recovered: %v %s", d.Failures(), h.events())
	}
	d.Round(ctx)
	if len(h.got) != 2 {
		t.Errorf("duplicates after recovery: %d", len(h.got))
	}
}

func TestDispatcherClientErrorIsFinalForTheAttempt(t *testing.T) {
	h := newHook()
	defer h.ts.Close()
	h.code = 404
	d := NewDispatcher(t.TempDir())
	d.Routes = func() []Route { return []Route{{Webhook: h.ts.URL}} }
	d.Firing = func() []Firing { return fire(nil, al("h1", "stale", Warn)) }
	d.Sleep = func(time.Duration) { t.Error("slept on a 404") }
	d.Round(context.Background())
	if h.hits != 1 || len(d.Failures()) != 1 {
		t.Fatalf("hits %d failures %v", h.hits, d.Failures())
	}
}
