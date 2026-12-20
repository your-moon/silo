package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/your-moon/silo/internal/scan"
)

type waitIOOpts struct {
	threshold float64
	metric    string
	timeout   time.Duration
	poll      time.Duration
	quiet     bool
}

func readPSI() (some, full float64, ok bool) {
	b, err := os.ReadFile("/proc/pressure/io")
	if err != nil {
		return 0, 0, false
	}
	some, full, err = scan.ParsePSI(string(b))
	return some, full, err == nil
}

func waitIO(ctx context.Context, read func() (some, full float64, ok bool), opts waitIOOpts, stderr io.Writer) error {
	if opts.metric != "full" && opts.metric != "some" {
		return fmt.Errorf("invalid --metric %q (want \"full\" or \"some\")", opts.metric)
	}
	if opts.threshold < 0 {
		return fmt.Errorf("invalid --threshold %v (want >= 0)", opts.threshold)
	}
	if opts.poll <= 0 {
		opts.poll = time.Second
	}

	pick := func() (float64, bool) {
		some, full, ok := read()
		if !ok {
			return 0, false
		}
		if opts.metric == "some" {
			return some, true
		}
		return full, true
	}

	val, ok := pick()
	if !ok || val < opts.threshold {
		return nil
	}

	start := time.Now()
	if !opts.quiet && stderr != nil {
		fmt.Fprintf(stderr, "silo wait-io: io.%s.avg10=%.2f >= %.2f; waiting (max %s)\n", opts.metric, val, opts.threshold, opts.timeout)
	}

	deadline := start.Add(opts.timeout)
	if opts.timeout <= 0 {
		if !opts.quiet && stderr != nil {
			fmt.Fprintf(stderr, "silo wait-io: timeout reached after %s (last io.%s.avg10=%.2f); proceeding\n", time.Since(start).Round(time.Millisecond), opts.metric, val)
		}
		return nil
	}

	ticker := time.NewTicker(opts.poll)
	defer ticker.Stop()

	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			if !opts.quiet && stderr != nil {
				fmt.Fprintf(stderr, "silo wait-io: timeout reached after %s (last io.%s.avg10=%.2f); proceeding\n", time.Since(start).Round(time.Millisecond), opts.metric, val)
			}
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
			if !opts.quiet && stderr != nil {
				fmt.Fprintf(stderr, "silo wait-io: timeout reached after %s (last io.%s.avg10=%.2f); proceeding\n", time.Since(start).Round(time.Millisecond), opts.metric, val)
			}
			return nil
		case <-ticker.C:
			timer.Stop()
		}

		val, ok = pick()
		if !ok || val < opts.threshold {
			if !opts.quiet && stderr != nil {
				fmt.Fprintf(stderr, "silo wait-io: resumed after %s (io.%s.avg10=%.2f)\n", time.Since(start).Round(time.Millisecond), opts.metric, val)
			}
			return nil
		}
	}
}

func cmdWaitIO(args []string) error {
	fs := flag.NewFlagSet("wait-io", flag.ExitOnError)
	var opts waitIOOpts
	fs.Float64Var(&opts.threshold, "threshold", 20.0, "wait while /proc/pressure/io avg10 is at or above this percentage")
	fs.StringVar(&opts.metric, "metric", "full", `PSI metric to gate on: "full" or "some"`)
	fs.DurationVar(&opts.timeout, "timeout", 60*time.Second, "max time to wait before proceeding anyway (fail-open)")
	fs.DurationVar(&opts.poll, "poll", time.Second, "polling interval while waiting")
	fs.BoolVar(&opts.quiet, "quiet", false, "suppress stderr wait/resume messages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return waitIO(ctx, readPSI, opts, os.Stderr)
}
