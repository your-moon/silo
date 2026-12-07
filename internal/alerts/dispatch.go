package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	// WebhookTimeout and WebhookRetries: a POST is tried 1 + 3 times, 10 s each, backing off 1 s, 3 s, 9 s.
	WebhookTimeout = 10 * time.Second
	WebhookRetries = 3
	// CoolDown is how long a webhook that failed a whole round is left alone,
	// so a dead URL costs one round of retries per 5 minutes, not one per push.
	CoolDown = 5 * time.Minute

	stateFile = "alerts-state.json"
)

// Failure is the last delivery that did not get through to a webhook.
type Failure struct {
	Webhook string    `json:"webhook"` // redacted: scheme://host only
	Event   string    `json:"event"`
	Key     string    `json:"key"`
	Error   string    `json:"error"`
	Time    time.Time `json:"time"`
	Pending int       `json:"pending"` // messages waiting behind it
}

type persisted struct {
	Hooks    State              `json:"hooks"`
	Failures map[string]Failure `json:"failures,omitempty"` // by full webhook URL
}

// Dispatcher runs on the pool server: it turns the alerts that hold into
// webhook messages, each once, and a resolved message when one clears.
type Dispatcher struct {
	Dir    string              // holds alerts-state.json (mode 0600: webhook URLs can carry secrets)
	Routes func() []Route      // the current routes (fleet.yaml)
	Firing func() []Firing     // every alert that holds now
	HTTP   *http.Client        // default: WebhookTimeout
	Sleep  func(time.Duration) // test hook
	Now    func() time.Time    // test hook

	round sync.Mutex
	mu    sync.Mutex // guards st, cool
	st    persisted
	ready bool
	cool  map[string]time.Time
	kick  chan struct{}
}

func (d *Dispatcher) init() {
	if d.kick == nil {
		d.kick = make(chan struct{}, 1)
	}
}

// NewDispatcher returns a Dispatcher with its kick channel ready.
func NewDispatcher(dir string) *Dispatcher {
	d := &Dispatcher{Dir: dir}
	d.init()
	return d
}

// Kick asks for a round soon (a snapshot just arrived). It never blocks.
func (d *Dispatcher) Kick() {
	if d == nil || d.kick == nil {
		return
	}
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Run does a round on every Kick (after a short wait that merges a burst of
// pushes into one) and at least every `every`, until ctx ends.
func (d *Dispatcher) Run(ctx context.Context, every time.Duration) {
	d.init()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		d.Round(ctx)
	}
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) load() {
	if d.ready {
		return
	}
	d.ready = true
	d.st = persisted{Hooks: State{}, Failures: map[string]Failure{}}
	if b, err := os.ReadFile(filepath.Join(d.Dir, stateFile)); err == nil {
		var p persisted
		if json.Unmarshal(b, &p) == nil {
			if p.Hooks != nil {
				d.st.Hooks = p.Hooks
			}
			if p.Failures != nil {
				d.st.Failures = p.Failures
			}
		}
	}
	d.cool = map[string]time.Time{}
}

func (d *Dispatcher) save() error {
	b, err := json.Marshal(d.st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(d.Dir, ".alerts-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(d.Dir, stateFile))
}

// Failures lists the webhooks whose last delivery failed, for the page. It
// never waits for a delivery in progress.
func (d *Dispatcher) Failures() []Failure {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.load()
	var out []Failure
	for _, f := range d.st.Failures {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// Round evaluates once: decide with Diff, deliver, record. Safe to call from
// several goroutines; rounds run one after the other.
func (d *Dispatcher) Round(ctx context.Context) {
	d.round.Lock()
	defer d.round.Unlock()
	routes, firing := d.Routes(), d.Firing()
	d.mu.Lock()
	d.load()
	deliveries, next := Diff(routes, firing, d.st.Hooks)
	d.st.Hooks = next
	for w := range d.st.Failures { // a route that is gone takes its failure with it
		if _, ok := next[w]; !ok {
			delete(d.st.Failures, w)
		}
	}
	d.mu.Unlock()
	byHook := map[string][]Delivery{}
	var order []string
	for _, dl := range deliveries {
		if len(byHook[dl.Webhook]) == 0 {
			order = append(order, dl.Webhook)
		}
		byHook[dl.Webhook] = append(byHook[dl.Webhook], dl)
	}
	for _, w := range order {
		if until, ok := d.cool[w]; ok && d.now().Before(until) {
			continue // failed recently: its messages wait
		}
		for i, dl := range byHook[w] {
			err := d.post(ctx, dl) // no lock held: this can take minutes
			d.mu.Lock()
			if err != nil {
				d.st.Failures[w] = Failure{Webhook: Redact(w), Event: dl.Event, Key: dl.Alert.Key, Error: Scrub(err.Error(), w), Time: d.now().UTC(), Pending: len(byHook[w]) - i}
				d.cool[w] = d.now().Add(CoolDown)
				d.mu.Unlock()
				break // the rest wait for the next round: one dead webhook must not cost a retry cycle per alert
			}
			delete(d.st.Failures, w)
			if dl.Event == EventFiring {
				e := d.st.Hooks[w][dl.Alert.Key]
				e.Delivered = true
				d.st.Hooks[w][dl.Alert.Key] = e
			} else {
				delete(d.st.Hooks[w], dl.Alert.Key)
			}
			d.mu.Unlock()
		}
	}
	d.mu.Lock()
	d.save()
	d.mu.Unlock()
}

// Scrub removes the webhook URL from an error text: net/http puts the whole URL in its errors.
func Scrub(msg, webhook string) string {
	return string(bytes.ReplaceAll([]byte(msg), []byte(webhook), []byte(Redact(webhook))))
}

type wirePayload struct {
	Event   string    `json:"event"` // firing | resolved
	Host    string    `json:"host"`
	Key     string    `json:"key"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	Text    string    `json:"text"` // one line, for chat webhooks
	Time    time.Time `json:"time"`
}

func payload(dl Delivery, now time.Time) []byte {
	a := dl.Alert
	text := fmt.Sprintf("[%s] %s: %s", a.Level, a.Host, a.Message)
	if dl.Event == EventResolved {
		text = fmt.Sprintf("[resolved] %s: %s", a.Host, a.Message)
	}
	b, _ := json.Marshal(wirePayload{dl.Event, a.Host, a.Key, a.Level, a.Message, text, now.UTC()})
	return b
}

// post sends one message: 10 s per attempt, three retries after the first for
// network errors, 5xx and 429, backing off 1 s, 3 s, 9 s. Other 4xx answers
// are final.
func (d *Dispatcher) post(ctx context.Context, dl Delivery) error {
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: WebhookTimeout}
	}
	sleep := d.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	body := payload(dl, d.now())
	wait := time.Second
	var last error
	for attempt := 0; attempt <= WebhookRetries; attempt++ {
		if attempt > 0 {
			sleep(wait)
			wait *= 3
		}
		actx, cancel := context.WithTimeout(ctx, WebhookTimeout)
		req, err := http.NewRequestWithContext(actx, http.MethodPost, dl.Webhook, bytes.NewReader(body))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			cancel()
			last = err
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
		resp.Body.Close()
		cancel()
		code := resp.StatusCode
		switch {
		case code/100 == 2:
			return nil
		case code/100 == 4 && code != http.StatusTooManyRequests && code != http.StatusRequestTimeout:
			return fmt.Errorf("webhook answered %d", code)
		}
		last = fmt.Errorf("webhook answered %d", code)
	}
	return fmt.Errorf("gave up after %d attempts: %w", WebhookRetries+1, last)
}
