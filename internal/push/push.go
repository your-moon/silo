// Package push sends a snapshot to a pool server. A failed push never
// touches the local snapshot: the caller saved it before calling.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

const (
	Retries = 3 // after the first attempt
	Timeout = 10 * time.Second
)

// ReplayHeader marks a snapshot sent late from the agent's backlog: the
// server then does not read its age as a clock error.
const ReplayHeader = "X-Silo-Replay"

type Client struct {
	URL    string
	Token  string
	HTTP   *http.Client
	Sleep  func(time.Duration) // test hook
	Replay bool                // send ReplayHeader
}

// Refused is a final answer from the server: retrying the same snapshot cannot help.
type Refused struct {
	Code int
	Msg  string
}

func (r *Refused) Error() string { return r.Msg }

func ReadToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return t, nil
}

// Endpoint accepts a base URL or the full snapshots URL.
func Endpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("bad URL %q: want http://host:port", raw)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/v1/snapshots"
	}
	return u.String(), nil
}

// SendPulse posts what a host reports every minute, once: the next pulse repeats what this one could not deliver.
func (c *Client) SendPulse(ctx context.Context, m any) error {
	endpoint, err := Endpoint(c.URL)
	if err != nil {
		return err
	}
	endpoint, ok := strings.CutSuffix(endpoint, "/snapshots")
	if !ok {
		return fmt.Errorf("bad URL %q: want http://host:port", c.URL)
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	err = c.once(ctx, endpoint+"/pulse", body)
	if p, ok := err.(permanent); ok {
		return p.error
	}
	return err
}

type permanent struct{ error }

func (c *Client) once(ctx context.Context, endpoint string, body []byte) error {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: Timeout}
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return permanent{err}
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	if c.Replay {
		req.Header.Set(ReplayHeader, "1")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests:
		return permanent{&Refused{resp.StatusCode, fmt.Sprintf("server refused it: %s: %s", resp.Status, strings.TrimSpace(string(msg)))}}
	}
	return fmt.Errorf("server answered %s", resp.Status)
}

// Send posts snap, retrying network errors and 5xx answers with backoff
// (1 s, 3 s, 9 s). A 4xx answer is final: retrying cannot fix a bad token or schema.
func (c *Client) Send(ctx context.Context, snap *scan.Snapshot) error {
	endpoint, err := Endpoint(c.URL)
	if err != nil {
		return err
	}
	body, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	sleep := c.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	wait := time.Second
	var last error
	for attempt := 0; attempt <= Retries; attempt++ {
		if attempt > 0 {
			sleep(wait)
			wait *= 3
		}
		last = c.once(ctx, endpoint, body)
		if last == nil {
			return nil
		}
		if p, ok := last.(permanent); ok {
			return p.error
		}
	}
	return fmt.Errorf("push failed after %d attempts: %w", Retries+1, last)
}
