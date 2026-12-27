package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// A pod can go away with the check that it has: its node went, or the hand-in's code took more
// memory or disk than the pod may have, or ended the executor. Tried again for ever,
// such a hand-in would never get a verdict, nor a spec with such a fake its lock card. So
// a check has a few pods for it, and says what the hand-in does once it ended them all.

// stream is a reader that remembers how it ended: whole, or because something broke.
type stream struct {
	io.Reader
	whole, broke atomic.Bool
}

func (s *stream) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	switch {
	case errors.Is(err, io.EOF):
		s.whole.Store(true)
	case err != nil:
		s.broke.Store(true)
	}
	return n, err
}

// goneError is how a call to a pod ended that got all that it was to check and then went away,
// or gave no answer for as long as it may live.
type goneError struct {
	err error
	// times is how many pods went that way, one after the other.
	times int
	// after is how long the last one had, if it was still there then.
	after time.Duration
}

func (e *goneError) Error() string { return e.err.Error() }
func (e *goneError) Unwrap() error { return e.err }

// why says it of a hand-in, whose code is all that ran in those pods besides the checker's own.
func (e *goneError) why() string {
	if e.after > 0 {
		return fmt.Sprintf("it stopped the check that it was in: the machine that its tests ran on gave no answer for %s, though each step there has a time limit of its own", e.after)
	}
	return fmt.Sprintf("it ended the machine that its tests ran on, each of the %d times that they were tried, as a change does that takes more memory or disk than there is", e.times)
}

// mostGone is how many pods may go away with one hand-in before a check says that this is what
// it does. Any one of them can have gone for a reason of its own, such as its node's.
const mostGone = 3

// again runs one phase of a check anew when its pod went away with it, for up to mostGone pods.
// One that had all its time isn't tried again, since that would take as long once more.
func again(ctx context.Context, call func() (response, error)) (response, error) {
	for times := 1; ; times++ {
		res, err := call()
		var gone *goneError
		if !errors.As(err, &gone) {
			return res, err
		}
		gone.times = times
		if gone.after > 0 || times == mostGone {
			return response{}, err
		}
		slog.WarnContext(ctx, "a check's pod went away", "times", times, "err", err)
	}
}

// blame says what a hand-in did to its pods, by the error that again returned. That holds
// only if a pod without the hand-in does its work now, so one compiles the base. If
// it doesn't, and for any other error, the check couldn't run.
func (s *Sandbox) blame(ctx context.Context, spec problems.Loaded, b specBase, err error) (why string, _ error) {
	var gone *goneError
	if !errors.As(err, &gone) {
		return "", err
	}
	c, _, cerr := s.compile(ctx, spec, b, b.built)
	if cerr != nil {
		if ctx.Err() == nil {
			s.kept.drop(b.built) // the next check starts without it, in case it is what went wrong
		}
		return "", fmt.Errorf("%w (nor does a pod without the hand-in work now: %w)", err, cerr)
	}
	_ = c.file.Close()
	slog.WarnContext(ctx, "a hand-in ends its pods", "task", spec.Metadata.Name, "err", err)
	return gone.why(), nil
}
