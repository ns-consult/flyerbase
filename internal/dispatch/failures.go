package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Reasons an event was given up on, in the Flyerbase-Reason header.
const (
	ReasonRejected         = "rejected"
	ReasonRetriesExhausted = "retries-exhausted"
	ReasonUnparseable      = "unparseable"
	ReasonTooManyHops      = "too-many-hops"
)

// Headers of the dead letter stream's messages.
const (
	headerReason         = "Flyerbase-Reason"
	headerStatus         = "Flyerbase-Status"
	headerAttempts       = "Flyerbase-Attempts"
	headerTimeout        = "Flyerbase-Timeout" // the trigger's, if the last attempt took longer
	headerTrigger        = "Flyerbase-Trigger"
	headerSourceStream   = "Flyerbase-Source-Stream"
	headerSourceSequence = "Flyerbase-Source-Sequence"
	// headerRequest is, on the outcome of a resend, the sequence of the
	// request that it answers.
	headerRequest = "Flyerbase-Resend-Request"
)

// The dead letter stream holds three kinds of messages, per trigger:
//
//	{prefix}.{trigger}                a failure: the event, and why
//	{prefix}.{trigger}.resend.{seq}   a request to send failure seq again,
//	                                  or the mark that somebody lets go of it
//	{prefix}.{trigger}.failed.{seq}   the outcome, when that failed again
//
// Requests and outcomes only name the failure. So a failed event's content is
// stored once and is gone 14 days after it first failed, however often it is
// sent again (docs/erasure.md). A failure that the function has accepted is
// deleted, as is one that somebody lets go of (Forget); its requests and
// outcomes expire.
const (
	tokenResend = "resend"
	tokenFailed = "failed"
)

// DeadLetterNames returns the dead letter stream of a project env and the
// prefix of its subjects.
func DeadLetterNames(project, env string) (stream, prefix string) {
	return subject.EnvStream(project, env, "DLQ"), fmt.Sprintf("%s.%s.%s.dlq", subject.Root, project, env)
}

// Failure is an event that the dispatcher gave up on.
type Failure struct {
	// ID names the failure in its project env, for as long as it is kept.
	ID string
	// Trigger is the function's trigger.
	Trigger string
	// At, Reason, Status and Attempts are of the last time it was given up
	// on. Status is 0 if the function didn't answer or wasn't asked.
	At       time.Time
	Reason   string
	Status   int
	Attempts int
	// Timeout is the trigger's timeout if the last attempt took longer than
	// that, and 0 if it didn't.
	Timeout time.Duration
	// Resent is when it was sent again, if the function has neither
	// accepted it nor failed on it since.
	Resent time.Time

	seq          uint64 // of its message
	sourceStream string // where the event itself is, or was
	sourceSeq    uint64
	lastRequest  uint64 // the sequence of the newest request or mark, 0 for none
	forgotten    bool   // somebody has let go of it, and it isn't deleted yet
	lastAnswered uint64 // the request that At, Reason, Status and Attempts answer
}

// failureID is the message's sequence and the end of its time in microseconds.
// With the time, an id from a stream that was lost and made anew names
// nothing, and not some other failure.
func failureID(seq uint64, at time.Time) string {
	return fmt.Sprintf("%d-%04x", seq, uint16(at.UnixMicro())) //nolint:gosec // its last 16 bits
}

var (
	// ErrNoFailure means that there is no failure with the id: it never
	// was, its function has accepted it, somebody has let go of it, or it is
	// older than 14 days.
	ErrNoFailure = errors.New("no such failed event")
	// ErrResent means that a failure is on its way to its function already.
	ErrResent = errors.New("it was sent again already, and its function hasn't answered yet")
	// ErrUnreadable is one of two failures that no resend can mend.
	ErrUnreadable = errors.New(ReasonUnparseable + ": what came can't be read as an event, so no function can get it")
	// ErrTooManyHops is the other of the two.
	ErrTooManyHops = fmt.Errorf("%s: %d events in a row led to this one, each set off by the one before, and the chain ends there", ReasonTooManyHops, event.MaxHops)
	// ErrNoFunction means that nothing delivers to the function.
	ErrNoFunction = errors.New("nothing delivers to this function: no running dispatcher has a trigger of this name")
)

// Failures reads the dead letter stream of one project env, and asks for its
// events to be sent again.
type Failures struct {
	JS     jetstream.JetStream
	Stream string
	Prefix string
}

// List returns the failures of a trigger, or of all with "", newest first. It
// reads only the messages' headers, never an event.
func (f Failures) List(ctx context.Context, trigger string) ([]Failure, error) {
	filters := []string{f.Prefix + ".>"}
	if trigger != "" {
		if !validToken(trigger) {
			return nil, nil
		}
		filters = []string{f.Prefix + "." + trigger, f.Prefix + "." + trigger + ".>"}
	}
	bySeq := map[uint64]*Failure{}
	err := f.each(ctx, filters, func(m jetstream.Msg, md *jetstream.MsgMetadata) {
		tok := strings.Split(strings.TrimPrefix(m.Subject(), f.Prefix+"."), ".")
		if len(tok) == 1 {
			x := &Failure{ID: failureID(md.Sequence.Stream, md.Timestamp), Trigger: tok[0], seq: md.Sequence.Stream}
			x.outcome(m.Headers(), md.Timestamp)
			x.sourceStream = m.Headers().Get(headerSourceStream)
			x.sourceSeq, _ = strconv.ParseUint(m.Headers().Get(headerSourceSequence), 10, 64)
			bySeq[x.seq] = x
			return
		}
		if len(tok) == 3 {
			// Without its failure, a request or an outcome is a leftover.
			if seq, err := strconv.ParseUint(tok[2], 10, 64); err == nil && bySeq[seq] != nil {
				bySeq[seq].apply(tok[1], m.Headers(), md.Sequence.Stream, md.Timestamp)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	out := make([]Failure, 0, len(bySeq))
	for _, x := range bySeq {
		out = append(out, *x)
	}
	slices.SortFunc(out, func(a, b Failure) int {
		if c := b.At.Compare(a.At); c != 0 {
			return c
		}
		return cmp.Compare(b.seq, a.seq)
	})
	return out, nil
}

func (x *Failure) outcome(h nats.Header, at time.Time) {
	x.At, x.Reason = at, h.Get(headerReason)
	x.Status, _ = strconv.Atoi(h.Get(headerStatus))
	x.Attempts, _ = strconv.Atoi(h.Get(headerAttempts))
	x.Timeout, _ = time.ParseDuration(h.Get(headerTimeout))
}

// statusTimedOut stands in for the status of an attempt that was cut off
// because the trigger's timeout was over.
const statusTimedOut = -1

// setStatus says how the last attempt was answered.
func (t Trigger) setStatus(h nats.Header, status int) {
	h.Set(headerStatus, strconv.Itoa(max(status, 0)))
	if status == statusTimedOut {
		h.Set(headerTimeout, t.Timeout.String())
	}
}

// apply takes in a later message about the failure. The order of a request and
// an outcome doesn't matter: the outcome says which request it answers.
func (x *Failure) apply(kind string, h nats.Header, seq uint64, at time.Time) {
	switch kind {
	case tokenResend:
		x.lastRequest = seq
		if x.forgotten = h.Get(headerForget) != ""; x.forgotten {
			return
		}
		if seq > x.lastAnswered {
			x.Resent = at
		}
	case tokenFailed:
		// An outcome can be written twice, the second time after the next
		// request: it doesn't answer that one.
		answered, err := strconv.ParseUint(h.Get(headerRequest), 10, 64)
		if err != nil || answered < x.lastAnswered {
			return
		}
		x.outcome(h, at)
		if x.lastAnswered = answered; answered >= x.lastRequest {
			x.Resent = time.Time{}
		}
	}
}

// each calls fn with the headers of every message under filters that is in
// the stream now, in order.
func (f Failures) each(ctx context.Context, filters []string, fn func(jetstream.Msg, *jetstream.MsgMetadata)) error {
	stream, err := f.stream(ctx)
	if err != nil {
		return err
	}
	last := stream.CachedInfo().State.LastSeq
	cons, err := stream.CreateConsumer(ctx, jetstream.ConsumerConfig{
		FilterSubjects: filters, HeadersOnly: true, AckPolicy: jetstream.AckNonePolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy, MemoryStorage: true, InactiveThreshold: time.Minute,
	})
	if err != nil {
		return fmt.Errorf("read failed events: %w", err)
	}
	defer func() {
		_ = stream.DeleteConsumer(context.WithoutCancel(ctx), cons.CachedInfo().Name)
	}()
	for {
		batch, err := cons.FetchNoWait(500)
		if err != nil {
			return fmt.Errorf("read failed events: %w", err)
		}
		n := 0
		for m := range batch.Messages() {
			md, err := m.Metadata()
			if err != nil {
				return fmt.Errorf("read failed events: %w", err)
			}
			if md.Sequence.Stream > last {
				return nil
			}
			n++
			fn(m, md)
		}
		// In a cluster, the first pull can reach a server that hasn't yet
		// heard of the new consumer's subscription.
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrNoResponders) {
			return fmt.Errorf("read failed events: %w", err)
		}
		if n > 0 {
			continue
		}
		// An empty batch doesn't prove that nothing is left; the consumer's
		// own count does.
		info, err := cons.Info(ctx)
		if err != nil {
			return fmt.Errorf("read failed events: %w", err)
		}
		if info.NumPending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (f Failures) stream(ctx context.Context) (jetstream.Stream, error) {
	s, err := f.JS.Stream(ctx, f.Stream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, fmt.Errorf("no stream %s: no dispatcher has run for this project and environment", f.Stream)
	}
	return s, err
}

// Get returns one failure and its event as it is stored: what the function
// gets, or whatever could not be read.
func (f Failures) Get(ctx context.Context, id string) (*Failure, []byte, error) {
	stream, err := f.stream(ctx)
	if err != nil {
		return nil, nil, err
	}
	digits, _, _ := strings.Cut(id, "-")
	seq, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return nil, nil, ErrNoFailure
	}
	m, err := f.message(ctx, stream, seq)
	if err != nil {
		return nil, nil, err
	}
	if failureID(seq, m.Time) != id {
		return nil, nil, ErrNoFailure
	}
	trigger := strings.TrimPrefix(m.Subject, f.Prefix+".")
	x := &Failure{ID: id, Trigger: trigger, seq: seq}
	x.outcome(m.Header, m.Time)
	for _, kind := range []string{tokenResend, tokenFailed} {
		s, err := stream.GetLastMsgForSubject(ctx, f.about(trigger, kind, seq))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		} else if err != nil {
			return nil, nil, err
		}
		x.apply(kind, s.Header, s.Sequence, s.Time)
	}
	return x, eventOf(ctx, f.JS, m), nil
}

// message reads a failure's own message.
func (f Failures) message(ctx context.Context, stream jetstream.Stream, seq uint64) (*jetstream.RawStreamMsg, error) {
	if seq == 0 {
		return nil, ErrNoFailure
	}
	m, err := stream.GetMsg(ctx, seq)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, ErrNoFailure
	} else if err != nil {
		return nil, err
	}
	if t, ok := strings.CutPrefix(m.Subject, f.Prefix+"."); !ok || strings.Contains(t, ".") {
		return nil, ErrNoFailure // a request or an outcome
	}
	return m, nil
}

func (f Failures) about(trigger, kind string, seq uint64) string {
	return fmt.Sprintf("%s.%s.%s.%d", f.Prefix, trigger, kind, seq)
}

// deliversSubject is where the dispatchers that deliver a trigger's resends
// answer, outside of the dead letter stream.
func deliversSubject(prefix, trigger string) string { return prefix + "-delivers." + trigger }

// dispatcherWait is how long Resend waits for a dispatcher to answer when the
// last one that had the trigger is gone: the next one may be starting.
const dispatcherWait = 10 * time.Second

// hasConsumer reports whether the trigger's resend requests are read, by a
// dispatcher that runs or by the next one that has the trigger.
func (f Failures) hasConsumer(ctx context.Context, trigger string) (bool, error) {
	_, err := f.JS.Consumer(ctx, f.Stream, trigger)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		return false, nil
	}
	return err == nil, err
}

// hasFunction reports whether a running dispatcher delivers to the trigger.
// The consumer alone doesn't say so: it outlives its dispatcher, and the
// trigger may have been removed since.
func (f Failures) hasFunction(ctx context.Context, trigger string) (bool, error) {
	if !validToken(trigger) {
		return false, nil
	}
	for end := time.Now().Add(dispatcherWait); ; {
		if ok, err := f.hasConsumer(ctx, trigger); !ok {
			return false, err
		}
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		_, err := f.JS.Conn().RequestWithContext(rctx, deliversSubject(f.Prefix, trigger), nil)
		cancel()
		switch {
		case err == nil:
			return true, nil
		case ctx.Err() != nil:
			return false, ctx.Err()
		case !errors.Is(err, nats.ErrNoResponders) && !errors.Is(err, context.DeadlineExceeded):
			return false, err
		case time.Now().After(end):
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Resend asks the dispatcher to send a trigger's failures, as List or Get
// returned them, to its function again, in the order given. It returns what
// kept each from going, in the same order: nil, ErrResent and so on. Of two
// that ask at once, one gets ErrResent, or ErrForgotten if the other
// lets go of the failure. The second result is an error for all.
func (f Failures) Resend(ctx context.Context, trigger string, xs []Failure) ([]error, error) {
	if ok, err := f.hasFunction(ctx, trigger); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNoFunction
	}
	stream, err := f.stream(ctx)
	if err != nil {
		return nil, err
	}
	var requests []uint64
	errs := make([]error, len(xs))
	const batch = 256 // requests on their way at one time
	for start := 0; start < len(xs); start += batch {
		acks := map[int]jetstream.PubAckFuture{}
		end := min(start+batch, len(xs))
		for i, x := range xs[start:end] {
			i += start
			if errs[i] = x.resendable(); errs[i] != nil {
				continue
			}
			ack, err := f.JS.PublishMsgAsync(nats.NewMsg(f.about(trigger, tokenResend, x.seq)),
				jetstream.WithExpectLastSequencePerSubject(x.lastRequest))
			if err != nil {
				errs[i] = err
				continue
			}
			acks[i] = ack
		}
		for i, ack := range acks {
			var seq uint64
			switch seq, errs[i] = f.asked(ctx, ack); {
			case errs[i] == nil:
				requests = append(requests, seq)
			case errors.Is(errs[i], errOvertaken):
				errs[i] = f.resendOvertaken(ctx, stream, xs[i])
			}
		}
	}
	// If the trigger was removed meanwhile, the dispatcher took back the
	// requests that it saw after it had deleted the consumer. Later ones
	// find no consumer here, and are taken back here.
	if ok, err := f.hasConsumer(ctx, trigger); ok || err != nil {
		return errs, nil //nolint:nilerr // the requests are written, and errs says so
	}
	for _, seq := range requests {
		if err := takeBack(ctx, stream, seq); err != nil {
			return nil, err
		}
	}
	return nil, ErrNoFunction
}

// takeBackAll removes the requests that no function has answered of every
// trigger for which gone is true. Nobody will deliver those: their failures
// are failures again, and don't go by themselves if the function comes back.
func (f Failures) takeBackAll(ctx context.Context, gone func(trigger string) bool) error {
	triggers := map[string]bool{}
	err := f.each(ctx, []string{f.Prefix + ".*." + tokenResend + ".*"}, func(m jetstream.Msg, _ *jetstream.MsgMetadata) {
		if t, _, _ := strings.Cut(strings.TrimPrefix(m.Subject(), f.Prefix+"."), "."); gone(t) {
			triggers[t] = true
		}
	})
	if err != nil || len(triggers) == 0 {
		return err
	}
	stream, err := f.stream(ctx)
	if err != nil {
		return err
	}
	for t := range triggers {
		list, err := f.List(ctx, t)
		if err != nil {
			return err
		}
		for _, x := range list {
			if x.Resent.IsZero() {
				continue
			}
			if err := takeBack(ctx, stream, x.lastRequest); err != nil {
				return err
			}
		}
	}
	return nil
}

func takeBack(ctx context.Context, stream jetstream.Stream, request uint64) error {
	if err := stream.DeleteMsg(ctx, request); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
		return fmt.Errorf("take back a resend: %w", err)
	}
	return nil
}

func (x Failure) resendable() error {
	switch {
	case x.Reason == ReasonUnparseable:
		return ErrUnreadable
	case x.Reason == ReasonTooManyHops:
		return ErrTooManyHops
	case !x.Resent.IsZero():
		return ErrResent
	case x.forgotten:
		return ErrForgotten
	}
	return nil
}

func validToken(s string) bool { return s != "" && !strings.ContainsAny(s, ". *>\t\r\n") }

// eventOf is the event of a failure's message. Before resends existed, the
// firing of a schedule was kept as the schedule's template, without the id
// and the time that the function got: it gets them here.
func eventOf(ctx context.Context, js jetstream.JetStream, m *jetstream.RawStreamMsg) []byte {
	var ev event.Event
	if json.Unmarshal(m.Data, &ev) != nil || ev.Type != event.ScheduleFired ||
		ev.ID != "schedule-"+strings.TrimPrefix(ev.Subject, "schedules/") || !ev.Time.IsZero() {
		return m.Data
	}
	seq, err := strconv.ParseUint(m.Header.Get(headerSourceSequence), 10, 64)
	if err != nil {
		return m.Data
	}
	at := m.Time
	if s, err := js.Stream(ctx, m.Header.Get(headerSourceStream)); err == nil {
		if src, err := s.GetMsg(ctx, seq); err == nil {
			at = src.Time
		}
	}
	return schedule.Stamp(nats.Header{"Nats-Scheduler": {"legacy"}}, m.Data, seq, at)
}
