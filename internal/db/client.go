package db

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/scan"
	"github.com/your-moon/silo/internal/state"
)

// DefaultSocket is the daemon's socket: $SILO_DB_SOCKET, else /run/silo/db.sock when it exists, else db.sock
// in the state dir (a laptop run).
func DefaultSocket() string {
	if s := os.Getenv("SILO_DB_SOCKET"); s != "" {
		return s
	}
	if _, err := os.Stat("/run/silo/db.sock"); err == nil {
		return "/run/silo/db.sock"
	}
	return state.DefaultDir() + "/db.sock"
}

// Client talks to the daemon on its unix socket.
type Client struct {
	Sock string
	hc   *http.Client
}

func NewClient(sock string) *Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", sock)
	}}
	return &Client{Sock: sock, hc: &http.Client{Transport: tr}} // no overall timeout: a lease may wait for another job's build
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://silo-db"+path, rd)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("silo db daemon on %s: %w (is `silo db serve` running on this host, and are you in its socket group?)", c.Sock, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		var ew ErrorWire
		if json.Unmarshal(b, &ew) == nil && ew.Error != "" {
			return &APIError{Status: resp.StatusCode, Code: ew.Code, Msg: ew.Error}
		}
		return &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(b))}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// APIError is an error answer of the daemon.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string { return e.Msg }

func (c *Client) Engine(ctx context.Context) (EngineWire, error) {
	var e EngineWire
	return e, c.call(ctx, "GET", "/v1/engine", nil, &e)
}

func (c *Client) Lease(ctx context.Context, in LeaseWire) (ResultWire, error) {
	var r ResultWire
	return r, c.call(ctx, "POST", "/v1/lease", in, &r)
}

func (c *Client) Finish(ctx context.Context, id string, in FinishWire) (ResultWire, error) {
	var r ResultWire
	return r, c.call(ctx, "POST", "/v1/build/"+url.PathEscape(id)+"/finish", in, &r)
}

func (c *Client) Release(ctx context.Context, in ReleaseWire) (int, error) {
	var r struct {
		Released int `json:"released"`
	}
	err := c.call(ctx, "POST", "/v1/release", in, &r)
	return r.Released, err
}

func (c *Client) Sweep(ctx context.Context) (SweepReport, error) {
	var r SweepReport
	return r, c.call(ctx, "POST", "/v1/sweep", nil, &r)
}

func (c *Client) Status(ctx context.Context) (*scan.DBStatus, error) {
	var s scan.DBStatus
	return &s, c.call(ctx, "GET", "/v1/status", nil, &s)
}
