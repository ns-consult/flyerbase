package dispatch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// headerForget marks a message on a failure's resend subject that asks for
// nothing: it says that somebody lets go of the failure. Both kinds are there
// so that of two people who forget a failure and send it again, the first one
// wins: each publishes on this one subject, and only if nobody has since the
// last message that they know. The mark is never taken back, and it stays
// longer than the failure, so that no old list can send that one again.
const headerForget = "Flyerbase-Forget"

var (
	// ErrForgotten means that somebody has let go of a failure. Its event
	// is deleted, or will be if Forget is asked once more.
	ErrForgotten = errors.New("somebody has just let go of it (flyerbase functions forget), so it can't go to its function any more")
	// ErrBusy means that others keep changing a failure.
	ErrBusy = errors.New("somebody else is busy with this failed event: look at it and try again")
)

const (
	// forgetBatch is how many failures are marked, and then deleted, at one
	// time.
	forgetBatch = 256
	// deleters is how many are deleted at the same moment.
	deleters = 16
	// catchUp is how long to wait until a message can be read that kept
	// another from being written: with replicas, it is known a little later.
	catchUp = 5 * time.Second
)

// Forget takes failures, as List or Get returned them, off the list for good,
// and overwrites their events on the server's disk. After each part of them it
// calls done with what kept each from going, in the same order: nil, ErrResent
// for one that is on its way to its function and is left alone, ErrNoFailure
// for one that is gone, and so on. It stops with the error of done.
func (f Failures) Forget(ctx context.Context, xs []Failure, done func([]Failure, []error) error) error {
	stream, err := f.stream(ctx)
	if err != nil {
		return err
	}
	for len(xs) > 0 {
		part := xs[:min(forgetBatch, len(xs))]
		xs = xs[len(part):]
		if err := done(part, f.forget(ctx, stream, part)); err != nil {
			return err
		}
	}
	return nil
}

func (f Failures) forget(ctx context.Context, stream jetstream.Stream, xs []Failure) []error {
	errs := make([]error, len(xs))
	acks := make([]jetstream.PubAckFuture, len(xs))
	for i, x := range xs {
		if errs[i] = x.forgettable(); errs[i] == nil && !x.forgotten {
			acks[i], errs[i] = f.mark(x)
		}
	}
	var wg sync.WaitGroup
	free := make(chan struct{}, deleters)
	for i, x := range xs {
		if acks[i] != nil {
			_, errs[i] = f.asked(ctx, acks[i])
		}
		if errs[i] != nil && !errors.Is(errs[i], errOvertaken) {
			continue
		}
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			if errs[i] != nil {
				errs[i] = f.markAgain(ctx, stream, x)
			}
			if errs[i] == nil {
				errs[i] = erase(ctx, stream, x.seq)
			}
		})
	}
	wg.Wait()
	return errs
}

func (x Failure) forgettable() error {
	if !x.Resent.IsZero() {
		return ErrResent
	}
	return nil
}

// mark says that somebody lets go of x, unless something about x has changed.
func (f Failures) mark(x Failure) (jetstream.PubAckFuture, error) {
	m := nats.NewMsg(f.about(x.Trigger, tokenResend, x.seq))
	m.Header.Set(headerForget, "true")
	return f.JS.PublishMsgAsync(m, jetstream.WithExpectLastSequencePerSubject(x.lastRequest))
}

// markAgain is for a failure that has changed since it was read.
func (f Failures) markAgain(ctx context.Context, stream jetstream.Stream, x Failure) error {
	for range 10 {
		if _, err := f.overtaker(ctx, stream, x); err != nil {
			return err
		}
		now, _, err := f.Get(ctx, x.ID)
		if err != nil {
			return err
		}
		if x = *now; x.forgotten {
			return nil // by somebody else, and one of the two deletes it
		}
		if err := x.forgettable(); err != nil {
			return err
		}
		ack, err := f.mark(x)
		if err != nil {
			return err
		}
		if _, err = f.asked(ctx, ack); !errors.Is(err, errOvertaken) {
			return err
		}
	}
	return ErrBusy
}

// errOvertaken means that somebody else has written on a failure's resend
// subject since it was read.
var errOvertaken = errors.New("the failed event has changed")

// asked waits until a message on a resend subject is stored, and returns its
// sequence.
func (f Failures) asked(ctx context.Context, ack jetstream.PubAckFuture) (uint64, error) {
	select {
	case ok := <-ack.Ok():
		return ok.Sequence, nil
	case err := <-ack.Err():
		var api *jetstream.APIError
		if errors.As(err, &api) && (api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
			api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant) { // the second with replicas
			return 0, errOvertaken
		}
		return 0, err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// overtaker reads the message that somebody else wrote on x's resend subject
// after x was read. It is nil if they have taken it back.
func (f Failures) overtaker(ctx context.Context, stream jetstream.Stream, x Failure) (*jetstream.RawStreamMsg, error) {
	for end := time.Now().Add(catchUp); ; {
		m, err := stream.GetLastMsgForSubject(ctx, f.about(x.Trigger, tokenResend, x.seq))
		switch {
		case err != nil && !errors.Is(err, jetstream.ErrMsgNotFound):
			return nil, err
		case err == nil && m.Sequence > x.lastRequest:
			return m, nil
		case x.lastRequest != 0 && (err != nil || m.Sequence < x.lastRequest):
			return nil, nil
		case time.Now().After(end):
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// resendOvertaken says why x can't be sent again when somebody else was first.
func (f Failures) resendOvertaken(ctx context.Context, stream jetstream.Stream, x Failure) error {
	m, err := f.overtaker(ctx, stream, x)
	switch {
	case err != nil:
		return err
	case m == nil:
		return ErrBusy
	case m.Header.Get(headerForget) != "":
		return ErrForgotten
	}
	return ErrResent
}

// erase deletes a failure's message and overwrites it. ErrNoFailure means that
// it was gone.
func erase(ctx context.Context, stream jetstream.Stream, seq uint64) error {
	err := stream.SecureDeleteMsg(ctx, seq)
	if err == nil {
		return nil
	}
	// NATS has the same error for all that can go wrong with it.
	if _, look := stream.GetMsg(ctx, seq); errors.Is(look, jetstream.ErrMsgNotFound) {
		return ErrNoFailure
	}
	return fmt.Errorf("delete a failed event: %w", err)
}
