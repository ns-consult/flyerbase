package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/event"
)

// resendMetadata marks the consumers of resend requests.
const resendMetadata = "flyerbase-resend"

// applyResends makes the consumers of resend requests match the triggers:
// one per function's trigger, on the dead letter stream, however many shards
// the trigger has. Only the trigger's own function gets what it reads. The
// consumers that no trigger owns are deleted, also ones from before a restart,
// and then the requests that nobody will read are taken back.
func (d *Dispatcher) applyResends(ctx context.Context, triggers map[string]Trigger) error {
	want, live := map[string]Trigger{}, map[string]Trigger{}
	for _, t := range triggers {
		// The first shard shares its budget.
		if l, ok := live[t.base()]; !ok || t.Name < l.Name {
			live[t.base()] = t
		}
		t.Name, t.Base = t.base(), ""
		// Of a shard's settings only the source differs, and that is not used.
		t.Stream, t.Filter = d.DeadLetterStream, d.DeadLetterPrefix+"."+t.Name+"."+tokenResend+".*"
		t.Types, t.Fields, t.Path, t.StartAt, t.Schedule, t.Queue = nil, nil, "", time.Time{}, nil, ""
		want[t.Name] = t
	}
	for name, r := range d.resends {
		if t, ok := want[name]; ok && equal(t, r.t) {
			continue
		}
		r.cancel()
		<-r.done
		delete(d.resends, name)
	}
	stream, err := d.JS.Stream(ctx, d.DeadLetterStream)
	if err != nil {
		return fmt.Errorf("dead letter stream: %w", err)
	}
	var errs []error
	removed := d.resends == nil // the first time, look for what others left
	list := stream.ListConsumers(ctx)
	for info := range list.Info() {
		if _, ok := want[info.Name]; ok || info.Config.Metadata[resendMetadata] == "" {
			continue
		}
		if err := stream.DeleteConsumer(ctx, info.Name); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			errs = append(errs, fmt.Errorf("delete resend consumer %s: %w", info.Name, err))
		}
		removed = true
	}
	if err := list.Err(); err != nil {
		errs = append(errs, fmt.Errorf("list resend consumers: %w", err))
	}
	if removed {
		f := Failures{JS: d.JS, Stream: d.DeadLetterStream, Prefix: d.DeadLetterPrefix}
		if err := f.takeBackAll(ctx, func(t string) bool { _, ok := want[t]; return !ok }); err != nil {
			errs = append(errs, err)
		}
	}
	if d.resends == nil {
		d.resends = map[string]*runner{}
	}
	for name, t := range want {
		if _, ok := d.resends[name]; ok {
			continue
		}
		r, err := d.startResends(t, live[name])
		if err != nil {
			errs = append(errs, fmt.Errorf("trigger %s: resends: %w", name, err))
			continue
		}
		d.resends[name] = r
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) startResends(t, live Trigger) (*runner, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cons, err := d.JS.CreateOrUpdateConsumer(ctx, t.Stream, jetstream.ConsumerConfig{
		Durable:       t.Name,
		FilterSubject: t.Filter,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       t.Timeout + ackGrace,
		// handleResend counts the attempts. If the server did, a dispatcher
		// that dies during the last one would leave the request unanswered.
		MaxDeliver:    -1,
		MaxAckPending: t.MaxAckPending,
		// A request made while the dispatcher was away counts.
		DeliverPolicy: jetstream.DeliverAllPolicy,
		Metadata:      map[string]string{resendMetadata: "true"},
	})
	if err != nil {
		cancel()
		return nil, err
	}
	// Whoever asks for a resend asks here first whether somebody delivers it.
	sub, err := d.JS.Conn().Subscribe(deliversSubject(d.DeadLetterPrefix, t.Name), func(m *nats.Msg) { _ = m.Respond(nil) })
	if err != nil {
		cancel()
		return nil, err
	}
	stop := func() {
		_ = sub.Unsubscribe()
		cancel()
	}
	return d.consume(ctx, stop, t, d.budget(live), cons, nil, (*worker).handleResend)
}

// handleResend sends the failure that a request names to the function, with
// the trigger's retries. If the function accepts it the failure is deleted;
// if not, its outcome is written.
func (w *worker) handleResend(ctx context.Context, m jetstream.Msg) {
	md, err := m.Metadata()
	if err != nil {
		w.log.ErrorContext(ctx, "metadata", "err", err)
		_ = m.Nak()
		return
	}
	again := func(what string, err error) {
		w.log.ErrorContext(ctx, what, "err", err, "request", md.Sequence.Stream)
		_ = m.NakWithDelay(time.Second)
	}
	if m.Headers().Get(headerForget) != "" {
		_ = m.Ack() // nobody wants this one sent
		return
	}
	f := Failures{JS: w.d.JS, Stream: w.d.DeadLetterStream, Prefix: w.d.DeadLetterPrefix}
	seq, err := strconv.ParseUint(m.Subject()[strings.LastIndexByte(m.Subject(), '.')+1:], 10, 64)
	if err != nil {
		_ = m.Term() // not a request
		return
	}
	stream, err := f.stream(ctx)
	if err != nil {
		again("resend", err)
		return
	}
	failure, err := f.message(ctx, stream, seq)
	if errors.Is(err, ErrNoFailure) {
		_ = m.Ack() // accepted already, or too old
		return
	} else if err != nil {
		again("read failed event", err)
		return
	}
	outcomeSubject := f.about(w.t.Name, tokenFailed, seq)
	// A request that has its outcome isn't acted on again: the dispatcher may
	// have died before it acknowledged it, and a function that is removed and
	// comes back gets a new consumer, which reads every request.
	o, err := stream.GetLastMsgForSubject(ctx, outcomeSubject)
	if err == nil {
		if answered, _ := strconv.ParseUint(o.Header.Get(headerRequest), 10, 64); answered >= md.Sequence.Stream {
			_ = m.Ack()
			return
		}
	} else if !errors.Is(err, jetstream.ErrMsgNotFound) {
		again("read outcome", err)
		return
	}

	raw := eventOf(ctx, w.d.JS, failure)
	giveUp := func(reason string, status int) {
		w.log.WarnContext(ctx, "resent event failed again", "reason", reason, "status", status, "failure", failureID(failure.Sequence, failure.Time), "attempts", md.NumDelivered)
		out := nats.NewMsg(outcomeSubject)
		out.Header.Set(headerReason, reason)
		w.t.setStatus(out.Header, status)
		out.Header.Set(headerAttempts, strconv.FormatUint(md.NumDelivered, 10))
		out.Header.Set(headerRequest, strconv.FormatUint(md.Sequence.Stream, 10))
		if _, err := w.d.JS.PublishMsg(ctx, out); err != nil {
			again("write outcome", err)
			return
		}
		w.d.metrics.deadLetters.Add(ctx, 1, metric.WithAttributes(attribute.String("trigger", w.t.Name), attribute.String("reason", reason)))
		_ = m.Ack()
	}
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil || ev.ID == "" || ev.Type == "" {
		giveUp(ReasonUnparseable, 0)
		return
	}
	if ev.Hops >= event.MaxHops {
		giveUp(ReasonTooManyHops, 0)
		return
	}
	// The function sees the delivery of the event, not of the request.
	src := *md
	src.Stream = failure.Header.Get(headerSourceStream)
	src.Sequence.Stream, _ = strconv.ParseUint(failure.Header.Get(headerSourceSequence), 10, 64)
	_, res, status, ra, _, _ := w.attempt(ctx, &ev, raw, &src)
	if ctx.Err() != nil && res == retry {
		_ = m.Nak() // cut off, not answered: the next dispatcher sends it
		return
	}
	ctx = context.WithoutCancel(ctx) // what the function answered is kept, also while stopping
	n := int(md.NumDelivered)
	switch {
	case res == delivered:
		if err := stream.DeleteMsg(ctx, seq); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			again("remove accepted event", err)
			return
		}
		// The request stays until it expires, so that whoever still has the
		// failure on an old list can't send it once more.
		_ = m.Ack()
	case res == permanent:
		giveUp(ReasonRejected, status)
	case n >= w.t.MaxDeliver:
		giveUp(ReasonRetriesExhausted, status)
	default:
		_ = m.NakWithDelay(w.t.delay(n, ra))
	}
}
