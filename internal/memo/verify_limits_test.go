package memo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A refused token is refused again for refusedTTL without another GitLab call; after that GitLab is asked again.
func TestRefusedTokenIsNotAskedAgainForAMinute(t *testing.T) {
	e := newEnv(t, map[string]fakeJob{"tA": jobA})
	for i := 0; i < 20; i++ {
		if code, _ := e.do(t, "POST", k1, "garbage", rec()); code != 401 {
			t.Fatalf("request %d: %d, want 401", i, code)
		}
	}
	if n := e.gl.calls.Load(); n != 1 {
		t.Fatalf("20 requests with one garbage token made %d GitLab calls, want 1", n)
	}
	e.now = e.now.Add(refusedTTL + time.Second)
	e.do(t, "POST", k1, "garbage", rec())
	if n := e.gl.calls.Load(); n != 2 {
		t.Fatalf("after the refusal expired: %d GitLab calls, want 2", n)
	}
	// a good token is unaffected by the refused list
	if code, _ := e.do(t, "POST", k1, "tA", rec()); code != 201 {
		t.Fatalf("good token: %d", code)
	}
}

// Many different garbage tokens from one address: GitLab sees at most VerifyPerMinute calls, the rest get 429,
// and another address is still served.
func TestVerificationsArePerClientAddress(t *testing.T) {
	gl := newGitLab(t, map[string]fakeJob{"tA": jobA})
	v := NewVerifier(func() string { return gl.URL })
	noisy := WithClient(context.Background(), "203.0.113.9")
	limited := 0
	for i := 0; i < VerifyPerMinute+30; i++ {
		_, err := v.Verify(noisy, fmt.Sprintf("garbage-%d", i))
		if errors.Is(err, errTooManyVerifications) {
			limited++
		}
	}
	if n := gl.calls.Load(); n != VerifyPerMinute || limited != 30 {
		t.Fatalf("GitLab calls %d (want %d), limited %d (want 30)", n, VerifyPerMinute, limited)
	}
	if p, err := v.Verify(WithClient(context.Background(), "198.51.100.7"), "tA"); err != nil || p.ID != 10 {
		t.Fatalf("another address: %+v %v", p, err)
	}
	// a cached token costs nothing: the noisy address can still use a token it already verified
	if _, err := v.Verify(WithClient(context.Background(), "198.51.100.7"), "tA"); err != nil {
		t.Fatal(err)
	}
}

// At most maxFetch GitLab calls are in flight at once however many tokens ask together.
func TestGitLabCallsAreCappedInFlight(t *testing.T) {
	var cur, peak atomic.Int64
	release := make(chan struct{})
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		cur.Add(-1)
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer gl.Close()
	v := NewVerifier(func() string { return gl.URL })
	var wg sync.WaitGroup
	for i := 0; i < 3*maxFetch; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v.Verify(context.Background(), fmt.Sprintf("t%d", i))
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for cur.Load() < maxFetch && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // give any call over the cap time to show up
	close(release)
	wg.Wait()
	if p := peak.Load(); p != maxFetch {
		t.Fatalf("peak GitLab calls in flight %d, want %d", p, maxFetch)
	}
}
