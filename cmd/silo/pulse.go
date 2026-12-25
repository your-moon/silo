package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/your-moon/silo/internal/pulse"
	"github.com/your-moon/silo/internal/push"
)

// cmdPulse records the running CI jobs, the load of the last minute and the state of the warm databases, and sends
// them to the pool server.
func cmdPulse(args []string) error {
	var c common
	fs := flag.NewFlagSet("pulse", flag.ExitOnError)
	c.flags(fs)
	asJSON := fs.Bool("json", false, "print what was recorded as JSON")
	pushURL := fs.String("push", "", "send it to this pool server URL (the same as --server here: a pulse needs no config)")
	var ag agentFlags
	ag.flags(fs)
	fs.Parse(args)
	url := ag.server
	if url == "" {
		url = *pushURL
	}
	if url != "" && ag.tokenFile == "" {
		return fmt.Errorf("--server needs --token-file")
	}
	_, store, err := c.load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second) // the next one starts after a minute
	defer cancel()
	m, err := pulse.Take(ctx, store.Dir, "/", nil, time.Now())
	if err != nil {
		return err
	}
	if m.Host, err = os.Hostname(); err != nil {
		return err
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(m); err != nil {
			return err
		}
	}
	if url == "" {
		return nil
	}
	tok, err := push.ReadToken(ag.tokenFile)
	if err != nil {
		return fmt.Errorf("push: %w (the pulse is recorded here)", err)
	}
	err = (&push.Client{URL: url, Token: tok}).SendPulse(ctx, m)
	var no *push.Refused
	if errors.As(err, &no) && (no.Code == http.StatusNotFound || no.Code == http.StatusMethodNotAllowed) {
		return nil // a server from before the pulse: its pages still have the scans
	}
	if err != nil {
		return fmt.Errorf("push: %w (the pulse is recorded here, the next one carries it again)", err)
	}
	return nil
}
