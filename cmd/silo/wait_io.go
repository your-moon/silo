package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/pool"
	"github.com/your-moon/silo/internal/scan"
)

type waitIOOpts struct {
	threshold float64
	metric    string
	timeout   time.Duration
	poll      time.Duration
	quiet     bool

	// "some avg10" limits of the CPU and the memory pressure; 0 = that gate is off.
	maxCPU, maxMem   float64
	readCPU, readMem func() (some float64, ok bool)

	// peers are other hosts whose pressure counts as this one's, such as the machine a virtual runner is on;
	// readPeers asks the pool server for them.
	peers     []string
	readPeers func(ctx context.Context) (pool.PressureResponse, error)
}

const (
	peerTimeout = time.Second
	peerMaxAge  = 180 // seconds; a host reports every minute
	peerMaxBody = 1 << 20
)

// peerReader asks server for the pressure of every host.
func peerReader(server string) func(ctx context.Context) (pool.PressureResponse, error) {
	url := strings.TrimRight(strings.TrimSpace(server), "/") + "/api/v1/pressure"
	return func(ctx context.Context) (out pool.PressureResponse, err error) {
		ctx, cancel := context.WithTimeout(ctx, peerTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return out, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return out, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return out, fmt.Errorf("the pool server answered with status %d", resp.StatusCode)
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, peerMaxBody)).Decode(&out)
		return out, err
	}
}

func readPSI() (some, full float64, ok bool) {
	b, err := os.ReadFile("/proc/pressure/io")
	if err != nil {
		return 0, 0, false
	}
	some, full, err = scan.ParsePSI(string(b))
	return some, full, err == nil
}

// readSomePSI reads the "some avg10" of a /proc/pressure file.
func readSomePSI(path string) func() (float64, bool) {
	return func() (float64, bool) {
		b, err := os.ReadFile(path)
		if err != nil {
			return 0, false
		}
		return parseSomePSI(string(b))
	}
}

// parseSomePSI is scan.ParsePSI for the "some" line alone: before Linux 5.13 the CPU's file has no "full" line.
func parseSomePSI(text string) (float64, bool) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "avg10="); ok {
				n, err := strconv.ParseFloat(v, 64)
				return n, err == nil
			}
		}
	}
	return 0, false
}

// psiGate is one pressure that has to be below its limit before the job starts.
type psiGate struct {
	name  string // as in the log: io.full.avg10
	limit float64
	read  func() (float64, bool)
	val   float64 // the last reading
	over  bool    // it was at or above the limit; a pressure that cannot be read never is

	peerName string // as in the pool server's answer: io_psi
	ofPeer   func(pool.HostPressure) float64
	peer     string // the host val is of; empty: this one
}

func (g *psiGate) String() string {
	if g.peer != "" {
		return fmt.Sprintf("%s %s=%g%%", g.peer, g.peerName, g.val)
	}
	return fmt.Sprintf("%s=%.2f", g.name, g.val)
}

type peerPressure struct {
	host string
	pool.HostPressure
}

type psiGates []*psiGate

// blocked reads every gate and reports whether one holds the job up. A gate goes by the highest of this host's
// pressure and that of the peers.
func (gs psiGates) blocked(peers []peerPressure) bool {
	any := false
	for _, g := range gs {
		v, ok := g.read()
		g.peer = ""
		for _, p := range peers {
			if pv := g.ofPeer(p.HostPressure); !ok || pv > v {
				v, ok, g.peer = pv, true, p.host
			}
		}
		g.val, g.over = v, ok && v >= g.limit
		any = any || g.over
	}
	return any
}

// text lists the last readings: all of them, or those over their limit, with the limit when asked.
func (gs psiGates) text(onlyOver, limit bool) string {
	var parts []string
	for _, g := range gs {
		if onlyOver && !g.over {
			continue
		}
		s := g.String()
		if limit {
			s += fmt.Sprintf(" >= %.2f", g.limit)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func waitIO(ctx context.Context, read func() (some, full float64, ok bool), opts waitIOOpts, stderr io.Writer) error {
	if opts.metric != "full" && opts.metric != "some" {
		return fmt.Errorf("invalid --metric %q (want \"full\" or \"some\")", opts.metric)
	}
	for _, l := range []struct {
		flag string
		v    float64
	}{{"threshold", opts.threshold}, {"max-cpu-psi", opts.maxCPU}, {"max-mem-psi", opts.maxMem}} {
		if l.v < 0 {
			return fmt.Errorf("invalid --%s %v (want >= 0)", l.flag, l.v)
		}
	}
	if opts.poll <= 0 {
		opts.poll = time.Second
	}
	logf := func(format string, args ...any) {
		if !opts.quiet && stderr != nil {
			fmt.Fprintf(stderr, "silo wait-io: "+format+"\n", args...)
		}
	}

	readIO := func() (float64, bool) {
		some, full, ok := read()
		if !ok {
			return 0, false
		}
		if opts.metric == "some" {
			return some, true
		}
		return full, true
	}
	gates := psiGates{{name: "io." + opts.metric + ".avg10", limit: opts.threshold, read: readIO,
		peerName: "io_psi", ofPeer: func(p pool.HostPressure) float64 { return p.IOPSI }}}
	if opts.maxCPU > 0 {
		gates = append(gates, &psiGate{name: "cpu.some.avg10", limit: opts.maxCPU, read: opts.readCPU,
			peerName: "cpu_psi", ofPeer: func(p pool.HostPressure) float64 { return p.CPUPSI }})
	}
	if opts.maxMem > 0 {
		gates = append(gates, &psiGate{name: "memory.some.avg10", limit: opts.maxMem, read: opts.readMem,
			peerName: "mem_psi", ofPeer: func(p pool.HostPressure) float64 { return p.MemPSI }})
	}

	log := jobLogger(io.Discard, "wait-io")
	if !opts.quiet && stderr != nil {
		log = jobLogger(stderr, "wait-io")
	}
	said := map[string]bool{} // each reason once, not at every poll
	once := func(key string, say func()) {
		if !said[key] {
			said[key] = true
			say()
		}
	}
	blocked := func() bool {
		var peers []peerPressure
		if len(opts.peers) > 0 && opts.readPeers != nil {
			got, err := opts.readPeers(ctx)
			names := opts.peers
			if err != nil {
				names = nil
				once("unavailable", func() { log.Warn("wait_io_peers_unavailable", "error", err.Error()) })
			}
			for _, h := range names {
				if p, ok := got.Hosts[h]; ok && p.AgeSeconds <= peerMaxAge {
					peers = append(peers, peerPressure{h, p})
				} else {
					once("ignored "+h, func() { log.Warn("wait_io_peer_ignored", "peer", h, "known", ok, "age_seconds", p.AgeSeconds) })
				}
			}
		}
		any := gates.blocked(peers)
		for _, g := range gates {
			if g.over && g.peer != "" {
				once(g.peer+" "+g.peerName, func() {
					log.Info("wait_io_peer_pressure", "summary", "waiting on "+g.String(), "peer", g.peer, "pressure", g.peerName, "value", g.val, "limit", g.limit)
				})
			}
		}
		return any
	}
	if !blocked() {
		return nil
	}

	start := time.Now()
	logf("%s; waiting (max %s)", gates.text(true, true), opts.timeout)
	timedOut := func() error {
		logf("timeout reached after %s (last %s); proceeding", time.Since(start).Round(time.Millisecond), gates.text(true, false))
		return nil
	}
	if opts.timeout <= 0 {
		return timedOut()
	}

	deadline := time.NewTimer(opts.timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(opts.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return timedOut()
		case <-ticker.C:
		}
		if time.Since(start) >= opts.timeout { // both were ready and select took the ticker
			return timedOut()
		}
		if !blocked() {
			logf("resumed after %s (%s)", time.Since(start).Round(time.Millisecond), gates.text(false, false))
			return nil
		}
	}
}

func cmdWaitIO(args []string) error {
	fs := flag.NewFlagSet("wait-io", flag.ExitOnError)
	var opts waitIOOpts
	fs.Float64Var(&opts.threshold, "threshold", 20.0, "wait while /proc/pressure/io avg10 is at or above this percentage")
	fs.StringVar(&opts.metric, "metric", "full", `PSI metric to gate on: "full" or "some"`)
	fs.Float64Var(&opts.maxCPU, "max-cpu-psi", 0, "also wait while /proc/pressure/cpu some avg10 is at or above this percentage (0 = off)")
	fs.Float64Var(&opts.maxMem, "max-mem-psi", 0, "also wait while /proc/pressure/memory some avg10 is at or above this percentage (0 = off)")
	fs.DurationVar(&opts.timeout, "timeout", 60*time.Second, "max time to wait before proceeding anyway (fail-open)")
	fs.DurationVar(&opts.poll, "poll", time.Second, "polling interval while waiting")
	server := fs.String("server", os.Getenv("SILO_URL"), "pool server URL to ask for the pressure of each --peer (default $SILO_URL)")
	var peers listFlag
	fs.Var(&peers, "peer", "also wait while this host, as the pool server names it, is under pressure; repeatable (for a VM: the machine it runs on)")
	fs.BoolVar(&opts.quiet, "quiet", false, "suppress stderr wait/resume messages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts.readCPU, opts.readMem = readSomePSI("/proc/pressure/cpu"), readSomePSI("/proc/pressure/memory")
	opts.peers = peers
	if strings.TrimSpace(*server) != "" {
		opts.readPeers = peerReader(*server)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return waitIO(ctx, readPSI, opts, os.Stderr)
}
