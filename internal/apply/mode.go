package apply

import (
	"context"
	"errors"
	"time"

	"github.com/your-moon/silo/internal/config"
)

// ErrObserve is what a guarded executor answers in observe mode.
var ErrObserve = errors.New("observe mode: nothing is changed")

// Decision is what a mode lets one apply run do.
type Decision struct {
	Paused  bool   // exit at once
	Confirm bool   // actually delete (false: dry run)
	Message string // one line for the log
}

// Decide turns the config's mode and the --yes flag into what the run may do.
// paused does nothing; observe plans and re-checks every cycle but never
// deletes, whatever --yes says; auto deletes only with --yes.
func Decide(mode string, yes bool) Decision {
	switch mode {
	case config.ModePaused:
		return Decision{Paused: true, Message: "paused by config (mode: paused); nothing done"}
	case config.ModeObserve:
		return Decision{Message: "observe mode: planning only, logging what it would evict; nothing is deleted"}
	}
	return Decision{Confirm: yes}
}

// GuardExec is the last line behind Decide: in observe mode every call is
// refused before it reaches Inner, so even a bug that sets confirm cannot delete.
type GuardExec struct {
	Inner   Exec
	Observe bool
}

func (g GuardExec) RemoveImage(ctx context.Context, ref string) error {
	if g.Observe || g.Inner == nil {
		return ErrObserve
	}
	return g.Inner.RemoveImage(ctx, ref)
}

func (g GuardExec) RemoveVolume(ctx context.Context, name string) error {
	if g.Observe || g.Inner == nil {
		return ErrObserve
	}
	return g.Inner.RemoveVolume(ctx, name)
}

func (g GuardExec) PruneBuildCache(ctx context.Context, h int) error {
	if g.Observe || g.Inner == nil {
		return ErrObserve
	}
	return g.Inner.PruneBuildCache(ctx, h)
}

func (g GuardExec) RemoveDir(ctx context.Context, path string) error {
	if g.Observe || g.Inner == nil {
		return ErrObserve
	}
	return g.Inner.RemoveDir(ctx, path)
}

func (g GuardExec) EvictDir(ctx context.Context, path, mode string, cutoff time.Time) error {
	if g.Observe || g.Inner == nil {
		return ErrObserve
	}
	return g.Inner.EvictDir(ctx, path, mode, cutoff)
}
