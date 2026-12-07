// Package ratelimit counts events per key (a client address) in a sliding window.
package ratelimit

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// maxKeys bounds the memory of the table: when it is full, expired keys are dropped first and then new keys
// are counted under one shared key, so an attacker with many addresses cannot grow it without limit.
const maxKeys = 10000

const overflowKey = "*"

// Keyed allows N events per Window for each key. The zero value allows nothing: set N and Window.
type Keyed struct {
	N      int
	Window time.Duration

	mu sync.Mutex
	at map[string][]time.Time
}

func (l *Keyed) prune(key string, now time.Time) []time.Time {
	ts := l.at[key]
	keep := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < l.Window {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.at, key)
		return nil
	}
	l.at[key] = keep
	return keep
}

func (l *Keyed) slot(key string, now time.Time) string {
	if l.at == nil {
		l.at = map[string][]time.Time{}
	}
	if _, ok := l.at[key]; ok || len(l.at) < maxKeys {
		return key
	}
	for k := range l.at {
		l.prune(k, now)
	}
	if len(l.at) < maxKeys {
		return key
	}
	return overflowKey
}

// Blocked reports whether key already used up its events in the window. It counts nothing.
func (l *Keyed) Blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.at == nil {
		return false
	}
	return len(l.prune(l.slot(key, now), now)) >= l.N
}

// Add records one event for key.
func (l *Keyed) Add(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.slot(key, now)
	l.prune(k, now)
	l.at[k] = append(l.at[k], now)
}

// Allow records one event and reports whether it is within the limit (an event over the limit is not recorded).
func (l *Keyed) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.slot(key, now)
	if len(l.prune(k, now)) >= l.N {
		return false
	}
	l.at[k] = append(l.at[k], now)
	return true
}

// Addr is the client address of r (the TCP peer, without the port). Forwarding headers are not trusted: a
// client could set them to anything.
func Addr(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}
