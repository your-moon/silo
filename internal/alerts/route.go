package alerts

import (
	"fmt"
	"net/url"
	"sort"
)

// Match selects alerts. Every field that is set must match; an empty Match
// matches every alert.
type Match struct {
	Group string `yaml:"group"` // a fleet.yaml group the alert's host belongs to
	Host  string `yaml:"host"`
	Level string `yaml:"level"` // warn | crit
}

// Route sends the alerts it matches to one webhook.
type Route struct {
	Match   Match  `yaml:"match"`
	Webhook string `yaml:"webhook"`
}

// Matches reports whether the route takes the alert of a host in groups.
func (r Route) Matches(a Alert, groups []string) bool {
	if r.Match.Host != "" && r.Match.Host != a.Host {
		return false
	}
	if r.Match.Level != "" && r.Match.Level != a.Level {
		return false
	}
	if r.Match.Group != "" {
		found := false
		for _, g := range groups {
			if g == r.Match.Group {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Validate refuses a route that cannot work: a webhook that is not an http(s)
// URL or a level that is neither warn nor crit.
func (r Route) Validate() error {
	u, err := url.Parse(r.Webhook)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("webhook %q: want an http:// or https:// URL", Redact(r.Webhook))
	}
	switch r.Match.Level {
	case "", Warn, Crit:
	default:
		return fmt.Errorf("match.level %q: want warn or crit", r.Match.Level)
	}
	return nil
}

// Redact shows where a webhook URL points without its path or query, which
// usually hold the secret (a chat channel's token).
func Redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(invalid URL)"
	}
	return u.Scheme + "://" + u.Host
}

// Firing is an alert that holds now, with the groups of its host (for matching).
type Firing struct {
	Alert
	Groups []string
}

const (
	EventFiring   = "firing"
	EventResolved = "resolved"
)

// Entry is what the server remembers about one alert sent to one webhook.
type Entry struct {
	Alert     Alert `json:"alert"`
	Delivered bool  `json:"delivered"` // the firing message reached the webhook
}

// State is the per-webhook memory that makes each alert go out once:
// webhook URL -> alert key -> entry.
type State map[string]map[string]Entry

func (s State) clone() State {
	out := State{}
	for w, m := range s {
		out[w] = map[string]Entry{}
		for k, e := range m {
			out[w][k] = e
		}
	}
	return out
}

// Delivery is one message to send.
type Delivery struct {
	Webhook string
	Event   string // firing | resolved
	Alert   Alert
}

// Diff decides what to send. next is the state to keep before any delivery
// is attempted; the caller marks an entry Delivered after a firing message
// got through and deletes it after a resolved one did, so a failed POST is
// simply decided again on the next round.
//
//   - an alert a route matches that was never delivered to that webhook: firing
//   - an alert already delivered and still firing: nothing (once only)
//   - a delivered alert that no longer fires: resolved
//   - a never delivered alert that stopped firing, or an entry of a webhook no
//     route points at any more: dropped without a message
//
// Each webhook gets an alert once even when several routes name it.
func Diff(routes []Route, firing []Firing, st State) (out []Delivery, next State) {
	want := map[string]map[string]Alert{}
	for _, f := range firing {
		for _, r := range routes {
			if !r.Matches(f.Alert, f.Groups) {
				continue
			}
			if want[r.Webhook] == nil {
				want[r.Webhook] = map[string]Alert{}
			}
			want[r.Webhook][f.Key] = f.Alert
		}
	}
	live := map[string]bool{}
	for _, r := range routes {
		live[r.Webhook] = true
	}
	next = State{}
	for w := range live {
		next[w] = map[string]Entry{}
	}
	for w, alerts := range want {
		for k, a := range alerts {
			e := st[w][k] // zero value: not delivered
			e.Alert = a
			next[w][k] = e
			if !e.Delivered {
				out = append(out, Delivery{w, EventFiring, a})
			}
		}
	}
	for w, entries := range st {
		if !live[w] {
			continue
		}
		for k, e := range entries {
			if _, still := want[w][k]; still {
				continue
			}
			if e.Delivered {
				next[w][k] = e
				out = append(out, Delivery{w, EventResolved, e.Alert})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Webhook != b.Webhook {
			return a.Webhook < b.Webhook
		}
		if a.Event != b.Event { // resolved first: a cleared alert is old news
			return a.Event == EventResolved
		}
		return a.Alert.Key < b.Alert.Key
	})
	return out, next
}
