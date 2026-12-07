package push

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/your-moon/silo/internal/state"
)

// MaxBacklog is how many snapshots one run sends.
const MaxBacklog = 200

// Pending picks what to send: the snapshots after the last pushed one, oldest
// first, at most max of them (the oldest max: the rest go next run). With no
// record of a previous push only the newest is sent, so an upgraded agent does
// not replay its whole history. times is oldest first.
func Pending(times []time.Time, pushed time.Time, max int) []time.Time {
	if len(times) == 0 {
		return nil
	}
	if pushed.IsZero() {
		return times[len(times)-1:]
	}
	var out []time.Time
	for _, t := range times {
		if t.After(pushed) {
			out = append(out, t)
		}
	}
	if max > 0 && len(out) > max {
		out = out[:max]
	}
	return out
}

// BacklogResult is what Backlog did.
type BacklogResult struct {
	Sent    int
	Skipped []error // snapshots the server refused for good or that cannot be read; passed over
	Left    int     // still waiting after this run
}

// Backlog sends every snapshot the server has not got, oldest first, and
// records after each one that it arrived. It stops at the first snapshot that
// fails to send (network, 5xx, bad token): the local files are untouched and
// the next run starts from there. A snapshot the server refuses as malformed
// (400, 413, 422) or the agent cannot read is passed over, since retrying it
// would block every later one.
func Backlog(ctx context.Context, c *Client, st state.Store, max int) (BacklogResult, error) {
	var res BacklogResult
	times := st.Times()
	pend := Pending(times, st.Pushed(), max)
	newest := time.Time{}
	if len(times) > 0 {
		newest = times[len(times)-1]
	}
	for i, t := range pend {
		snap, err := st.ReadAt(t)
		if err != nil {
			res.Skipped = append(res.Skipped, fmt.Errorf("snapshot %s: %w", t.Format(time.RFC3339), err))
			if e := st.SetPushed(t); e != nil {
				return res, e
			}
			continue
		}
		cc := *c
		cc.Replay = !t.Equal(newest)
		if err := cc.Send(ctx, snap); err != nil {
			var ref *Refused
			if errors.As(err, &ref) && (ref.Code == http.StatusBadRequest || ref.Code == http.StatusRequestEntityTooLarge || ref.Code == http.StatusUnprocessableEntity) {
				res.Skipped = append(res.Skipped, fmt.Errorf("snapshot %s: %w", t.Format(time.RFC3339), err))
				if e := st.SetPushed(t); e != nil {
					return res, e
				}
				continue
			}
			res.Left = len(pend) - i
			return res, err
		}
		if err := st.SetPushed(t); err != nil {
			return res, err
		}
		res.Sent++
	}
	for _, t := range times {
		if t.After(st.Pushed()) {
			res.Left++
		}
	}
	return res, nil
}
