// Package agentcfg gives a host its effective config at the start of every scan
// and apply: the server's merged config if it answers in time and the text
// validates, else the last good copy kept in the state dir, else the local
// /etc/silo/silo.yaml.
package agentcfg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/config"
	"github.com/your-moon/silo/internal/push"
	"github.com/your-moon/silo/internal/topo"
)

const (
	SourceServer   = "server"
	SourceLastGood = "last-good"
	SourceLocal    = "local"

	LastGoodFile = "config-last-good.yaml"
	PeersFile    = "peers-last-good.json"
	ShaHeader    = "X-Silo-Config-Sha256"
	PeersHeader  = "X-Silo-Peers"   // response: JSON topo.Peers (guest growth for this host's disks, the backing host's PSI)
	IOFullHeader = "X-Silo-Io-Full" // request: this host's /proc/pressure/io "full avg10" right now
	FetchTimeout = 2 * time.Second
	maxBody      = 1 << 20
)

type Options struct {
	Server    string // pool server base URL; empty means no central config
	TokenFile string
	Host      string // default os.Hostname()
	LocalPath string // the local silo.yaml; empty means built-in defaults
	StateDir  string // holds the last good copy
	Persist   bool   // write the last good copy (not for print-roots run as root)
	Timeout   time.Duration
	HTTP      *http.Client
	PSI       func() (float64, bool) // this host's own pressure, sent with the fetch so the server has a fresh reading
}

type Result struct {
	Cfg    *config.Config
	Source string
	SHA    string
	Note   string // why the source is not the server
	Err    string // the server's config was refused; the text is in the message
	// Ignored lists the server config keys that would have widened what apply may delete beyond the host's
	// local file (config.Narrow); they did not take effect. The page shows each as an alert.
	Ignored []string

	Peers     *topo.Peers // what the server said about shared hardware (the last good copy when it did not answer)
	FetchedAt time.Time   // when Peers were fetched (zero for a saved copy: its PSI is never fresh)
}

// PressureFunc is the reading a walk back-off uses: own, raised to the backing host's pressure while that
// reading is at most 5 minutes old (it ages while the run goes on).
func (r *Result) PressureFunc(own func() (float64, bool)) func() (float64, bool) {
	if r == nil || r.Peers == nil || r.Peers.HostPSI == nil || r.FetchedAt.IsZero() {
		return own
	}
	host := r.Peers.HostPSI
	at := r.FetchedAt
	return func() (float64, bool) {
		v, ok := 0.0, false
		if own != nil {
			v, ok = own()
		}
		return topo.EffectivePSI(v, ok, host, time.Since(at))
	}
}

// GuestGrowth is what the guests this host backs may still grow, by mount.
func (r *Result) GuestGrowth() map[string]topo.GrowthInfo {
	if r == nil || r.Peers == nil {
		return nil
	}
	return r.Peers.Guests
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// errNoFleet means the server answered but has no fleet.yaml: not a failure, use the local file.
var errNoFleet = errors.New("server has no fleet.yaml")

// Resolve never fails while some config can be loaded: a server error falls
// back to last-good, then to the local file. Only an unreadable or invalid
// local file (and no last good) is an error.
func Resolve(ctx context.Context, o Options) (*Result, error) {
	if o.Server != "" {
		cfg, body, peers, err := fetch(ctx, o)
		switch {
		case err == nil:
			if o.Persist && o.StateDir != "" {
				if werr := writeLastGood(o.StateDir, body); werr != nil {
					fmt.Fprintln(os.Stderr, "silo: keeping the last good config:", werr)
				}
				if werr := writePeers(o.StateDir, peers); werr != nil {
					fmt.Fprintln(os.Stderr, "silo: keeping the last good peers:", werr)
				}
			}
			cfg, ignored := narrowToLocal(o, cfg)
			return &Result{Cfg: cfg, Source: SourceServer, SHA: sha(body), Peers: peers, FetchedAt: time.Now(), Ignored: ignored}, nil
		case errors.Is(err, errNoFleet):
			return local(o, "", "")
		default:
			res := &Result{}
			var refused *refusedError
			if errors.As(err, &refused) {
				res.Err = refused.Error()
			}
			note := err.Error()
			if cfg, body, lerr := readLastGood(o.StateDir); lerr == nil {
				res.Cfg, res.Ignored = narrowToLocal(o, cfg)
				res.Source, res.SHA, res.Note = SourceLastGood, sha(body), note
				res.Peers = readPeers(o.StateDir) // the growth term only raises a keep: an old one beats none
				return res, nil
			}
			return local(o, note, res.Err)
		}
	}
	return local(o, "", "")
}

// narrowToLocal limits a central config by the host's local file (config.Narrow). A missing or broken local
// file is an empty allow-list: the server can then change nothing that deletes.
func narrowToLocal(o Options, server *config.Config) (*config.Config, []string) {
	localCfg := config.Default()
	var pre []string
	if o.LocalPath == "" {
		pre = append(pre, "no local config file: nothing the server asks to delete is allowed")
	} else if b, err := os.ReadFile(o.LocalPath); err != nil {
		pre = append(pre, "local config file unreadable ("+err.Error()+"): nothing the server asks to delete is allowed")
	} else if lc, err := config.Parse(b, false); err != nil {
		pre = append(pre, "local config file invalid ("+err.Error()+"): nothing the server asks to delete is allowed")
	} else {
		localCfg = lc
	}
	cfg, notes := config.Narrow(localCfg, server)
	if len(pre) > 0 && !allowsNothingMore(server) {
		notes = append(pre, notes...)
	}
	return cfg, notes
}

// allowsNothingMore is true when the server config asks to delete nothing at all, so an empty allow-list
// costs it nothing and needs no alert.
func allowsNothingMore(c *config.Config) bool {
	return len(c.Apply.Volumes) == 0 && len(c.CleanPaths()) == 0
}

func local(o Options, note, errMsg string) (*Result, error) {
	res := &Result{Source: SourceLocal, Note: note, Err: errMsg}
	if o.LocalPath == "" {
		res.Cfg = config.Default()
		return res, nil
	}
	b, err := os.ReadFile(o.LocalPath)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Parse(b, false)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.LocalPath, err)
	}
	res.Cfg, res.SHA = cfg, sha(b)
	return res, nil
}

type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

func fetch(ctx context.Context, o Options) (*config.Config, []byte, *topo.Peers, error) {
	host := o.Host
	if host == "" {
		host, _ = os.Hostname()
	}
	u, err := url.Parse(strings.TrimRight(o.Server, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, nil, nil, fmt.Errorf("bad server URL %q", o.Server)
	}
	u.Path = "/api/v1/config/" + url.PathEscape(host)
	tok, err := push.ReadToken(o.TokenFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("no host token: %w", err)
	}
	t := o.Timeout
	if t <= 0 {
		t = FetchTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if o.PSI != nil {
		if v, ok := o.PSI(); ok {
			req.Header.Set(IOFullHeader, strconv.FormatFloat(v, 'f', 2, 64))
		}
	}
	hc := o.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("server unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading server config: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil, nil, errNoFleet
	case resp.StatusCode != http.StatusOK:
		return nil, nil, nil, fmt.Errorf("server answered %s: %s", resp.Status, strings.TrimSpace(string(body[:min(len(body), 200)])))
	}
	if want := resp.Header.Get(ShaHeader); want != sha(body) {
		return nil, nil, nil, &refusedError{"server config refused: sha256 does not match the " + ShaHeader + " header"}
	}
	cfg, err := config.Parse(body, true)
	if err != nil {
		return nil, nil, nil, &refusedError{"server config refused: " + err.Error()}
	}
	return cfg, body, parsePeers(resp.Header.Get(PeersHeader)), nil
}

func writeLastGood(dir string, body []byte) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, LastGoodFile))
}

func readLastGood(dir string) (*config.Config, []byte, error) {
	if dir == "" {
		return nil, nil, os.ErrNotExist
	}
	b, err := os.ReadFile(filepath.Join(dir, LastGoodFile))
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Parse(b, true)
	if err != nil {
		return nil, nil, err
	}
	return cfg, b, nil
}

// parsePeers reads the peers header; a missing or broken one means "nothing said" and never fails a run.
func parsePeers(h string) *topo.Peers {
	if h == "" {
		return nil
	}
	var p topo.Peers
	if err := json.Unmarshal([]byte(h), &p); err != nil {
		return nil
	}
	return &p
}

func writePeers(dir string, p *topo.Peers) error {
	if p == nil {
		p = &topo.Peers{}
	}
	p = &topo.Peers{Guests: p.Guests} // the PSI is only good for minutes: never kept
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".peers-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, PeersFile))
}

func readPeers(dir string) *topo.Peers {
	if dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, PeersFile))
	if err != nil {
		return nil
	}
	return parsePeers(string(b))
}
