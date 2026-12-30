package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// How far a function is with one change.
const (
	ReachWaiting  = "waiting"    // it hasn't got it yet
	ReachGiven    = "given"      // it has it, and may still be working on it
	ReachFinished = "finished"   // it is done with it, or had nothing to do
	ReachFailed   = "failed"     // it is on the list of failed events
	ReachResent   = "sent again" // it failed and was sent once more
	ReachNewer    = "newer"      // it began to listen after the change
)

// Reach is how far one function is with a change.
type Reach struct {
	Name, State string
	// Failure is there if the function failed on it, also if it was sent again.
	Failure *Failure
}

// Reached returns how far the functions are that listen to the document of the change
// at seq of a commit log's stream, by name. Like Statuses it only reads. It returns
// jetstream.ErrMsgNotFound if the stream no longer has the change.
func Reached(ctx context.Context, js jetstream.JetStream, project, env, stream string, seq uint64) ([]Reach, error) {
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return nil, err
	}
	change, err := s.GetMsg(ctx, seq)
	if err != nil {
		return nil, err
	}
	f := Failures{JS: js}
	f.Stream, f.Prefix = DeadLetterNames(project, env)
	triggers := map[string]bool{}
	dlq, err := js.Stream(ctx, f.Stream)
	kept := err == nil // else no dispatcher has run yet, and nothing has failed
	if err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, err
	}
	if kept {
		if err := eachConsumer(ctx, dlq, func(info *jetstream.ConsumerInfo) {
			if info.Config.Metadata[resendMetadata] != "" {
				triggers[info.Name] = true
			}
		}); err != nil {
			return nil, err
		}
	}
	out := []Reach{}
	if err := eachConsumer(ctx, s, func(info *jetstream.ConsumerInfo) {
		if name, ok := functionOf(info, triggers); ok && info.Config.Durable != "" && covers(info.Config.FilterSubject, change.Subject) {
			out = append(out, Reach{Name: name, State: reach(info, seq, change.Time)})
		}
	}); err != nil {
		return nil, err
	}
	// After the consumers: one that has given up on the change meanwhile looks as if it
	// were done with it.
	if kept && len(out) > 0 {
		failures, err := f.List(ctx, "")
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].failed(failures, stream, seq)
		}
	}
	slices.SortFunc(out, func(a, b Reach) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func eachConsumer(ctx context.Context, s jetstream.Stream, fn func(*jetstream.ConsumerInfo)) error {
	list := s.ListConsumers(ctx)
	for info := range list.Info() {
		fn(info)
	}
	return list.Err()
}

// failed looks for the change among the failures, of which the newest come first.
func (r *Reach) failed(failures []Failure, stream string, seq uint64) {
	for _, x := range failures {
		if x.Trigger == r.Name && x.sourceStream == stream && x.sourceSeq == seq {
			r.State, r.Failure = ReachFailed, &x
			if !x.Resent.IsZero() {
				r.State = ReachResent
			}
			return
		}
	}
}

// reach is how far a consumer is with the message at seq, written at that time, that
// its filter covers.
func reach(info *jetstream.ConsumerInfo, seq uint64, at time.Time) string {
	switch {
	case beganAfter(info, seq, at):
		return ReachNewer
	case seq > info.Delivered.Stream:
		return ReachWaiting
	case seq <= info.AckFloor.Stream || info.NumAckPending == 0:
		return ReachFinished
	}
	return ReachGiven
}

func beganAfter(info *jetstream.ConsumerInfo, seq uint64, at time.Time) bool {
	if info.Delivered.Consumer == 0 {
		// It has got nothing, so it is still where it began.
		return seq <= info.Delivered.Stream
	}
	switch c := info.Config; c.DeliverPolicy {
	case jetstream.DeliverNewPolicy:
		return at.Before(info.Created)
	case jetstream.DeliverByStartTimePolicy:
		return c.OptStartTime != nil && at.Before(*c.OptStartTime)
	case jetstream.DeliverByStartSequencePolicy:
		return seq < c.OptStartSeq
	}
	return false
}

// covers says whether a filter takes in a subject.
func covers(filter, subject string) bool {
	want, have := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, w := range want {
		switch {
		case i >= len(have):
			return false
		case w == ">":
			return true
		case w != "*" && w != have[i]:
			return false
		}
	}
	return len(want) == len(have)
}
