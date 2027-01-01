// Package dispatch delivers log events to functions: each trigger is one
// durable JetStream consumer whose subject filter is the compiled path
// pattern, and each event goes to the function as a binary-mode CloudEvent
// over HTTP. See ADR-0006 and spikes/triggers.
//
// Delivery is at least once. 2xx acks; 5xx, 408, 429, timeouts and
// connection errors retry with backoff (honoring Retry-After up to a cap);
// any other 4xx, an unparseable event, a chain past event.MaxHops, or
// exhausted retries goes to the dead letter stream with the reason.
package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var (
	tracer = otel.Tracer("github.com/ns-consult/flyerbase/internal/dispatch")
	meter  = otel.Meter("github.com/ns-consult/flyerbase/internal/dispatch")
)

// Trigger binds events on one stream to one function URL.
type Trigger struct {
	// Name is unique per project env; it names the durable consumer and the
	// dead letter subject.
	Name string
	// Base is the trigger's name before WithShards split it into one
	// trigger per shard; empty means Name. Canary splits, dead letters,
	// metrics and the Flyerbase-Trigger header use it.
	Base string
	// Stream and Filter select the events: Filter is a NATS subject filter,
	// such as a compiled document path pattern.
	Stream string
	Filter string
	// Types are CloudEvents types to deliver; empty delivers all.
	Types []string
	// Fields, if set, delivers a document's event only if one of these fields
	// is different after it, by their paths, such as address.city.
	Fields []string
	// Path, if set, delivers a document's event only if its path fits, for a
	// pattern that Filter can't say (subject.DocumentFilter).
	Path string
	// URL is the function's address.
	URL string
	// MaxDeliver is the attempts before dead-lettering. Default 5.
	MaxDeliver int
	// Backoff is the delay before retry n; the last entry repeats.
	// Default 1s, 5s, 30s.
	Backoff []time.Duration
	// Timeout per delivery. Default 30 s.
	Timeout time.Duration
	// RetryAfterMax caps a function's Retry-After. Default 5 minutes.
	RetryAfterMax time.Duration
	// Concurrency is in-flight deliveries per dispatcher replica. Default 20.
	Concurrency int
	// MaxAckPending is in-flight deliveries across all replicas, the
	// function's total budget. Default Concurrency.
	MaxAckPending int
	// Ordered delivers one event at a time, in log order.
	Ordered bool
	// StartAt is where a new consumer starts: zero time means new events
	// only.
	StartAt time.Time
	// Schedule, if set, makes this a scheduled trigger: WithSchedules sets
	// Stream and Filter to the schedule's fired events.
	Schedule *schedule.Spec
	// Queue, if set, makes this a task queue trigger: WithQueues sets
	// Stream and Filter to the queue, and its consumer starts at the oldest
	// waiting task.
	Queue string
	// RateLimit caps deliveries per second per dispatcher replica; 0 means
	// no limit.
	RateLimit float64
}

// WithQueues points each task queue trigger at its queue.
func WithQueues(env tasks.Env, ts []Trigger) ([]Trigger, error) {
	out := make([]Trigger, 0, len(ts))
	for _, t := range ts {
		if t.Queue != "" {
			if err := tasks.ValidQueue(t.Queue); err != nil {
				return nil, fmt.Errorf("trigger %s: %w", t.Name, err)
			}
			t.Stream, t.Filter = env.Stream(), env.QueueSubject(t.Queue)
			t.Types, t.StartAt = []string{event.TaskDispatched}, time.Time{}
		}
		out = append(out, t)
	}
	return out, nil
}

// WithSchedules points each scheduled trigger at its schedule's fired
// events and returns the schedules to Apply. A schedule is named after its
// trigger.
func WithSchedules(env schedule.Env, ts []Trigger) ([]Trigger, []schedule.Spec) {
	out := make([]Trigger, 0, len(ts))
	var specs []schedule.Spec
	for _, t := range ts {
		if t.Schedule != nil {
			s := *t.Schedule
			s.Name = t.Name
			specs = append(specs, s)
			t.Stream, t.Filter = env.Stream(), env.FiredSubject(t.Name)
			t.Types = []string{event.ScheduleFired}
		}
		out = append(out, t)
	}
	return out, specs
}

// base is the trigger's name before sharding.
func (t Trigger) base() string {
	if t.Base != "" {
		return t.Base
	}
	return t.Name
}

// WithShards splits each document trigger on a database of n shards into
// one trigger per shard stream, named {name}_s{k} (ADR-0013). Concurrency,
// MaxAckPending and RateLimit are divided between the shards, so the
// function's budget stays the same; an Ordered trigger is ordered per shard,
// that is per top-level document tree. n of 1 changes nothing.
func WithShards(project, env string, n int, ts []Trigger) ([]Trigger, error) {
	if n <= 1 {
		return ts, nil
	}
	out := make([]Trigger, 0, len(ts))
	for _, t := range ts {
		scope, ok := subject.DocumentScope(project, env, t.Filter)
		if !ok || t.Stream != scope.Stream() {
			out = append(out, t)
			continue
		}
		shards, err := scope.Shards(n)
		if err != nil {
			return nil, fmt.Errorf("trigger %s: %w", t.Name, err)
		}
		conc := t.Concurrency
		if conc <= 0 {
			conc = 20 // withDefaults
		}
		for _, sh := range shards {
			c := t
			c.Base, c.Name = t.base(), t.Name+"_s"+strconv.Itoa(sh.K)
			c.Stream = sh.Stream()
			c.Filter, _ = sh.Rebase(t.Filter)
			c.Concurrency = ceilDiv(conc, n)
			if t.MaxAckPending > 0 {
				c.MaxAckPending = ceilDiv(t.MaxAckPending, n)
			}
			c.RateLimit = t.RateLimit / float64(n)
			out = append(out, c)
		}
	}
	return out, nil
}

func ceilDiv(a, b int) int { return (a + b - 1) / b }

func (t Trigger) withDefaults() Trigger {
	if t.MaxDeliver <= 0 {
		t.MaxDeliver = 5
	}
	if len(t.Backoff) == 0 {
		t.Backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}
	}
	if t.Timeout <= 0 {
		t.Timeout = 30 * time.Second
	}
	if t.RetryAfterMax <= 0 {
		t.RetryAfterMax = 5 * time.Minute
	}
	if t.Concurrency <= 0 {
		t.Concurrency = 20
	}
	if t.Ordered {
		t.Concurrency, t.MaxAckPending = 1, 1
	}
	if t.MaxAckPending <= 0 {
		t.MaxAckPending = t.Concurrency
	}
	return t
}

func (t Trigger) validate() error {
	switch {
	case t.Name == "" || strings.ContainsAny(t.Name, ". *>"):
		return fmt.Errorf("trigger name %q", t.Name)
	case t.Stream == "" || t.Filter == "":
		return fmt.Errorf("trigger %s: stream and filter are required", t.Name)
	case !strings.HasPrefix(t.URL, "http://") && !strings.HasPrefix(t.URL, "https://"):
		return fmt.Errorf("trigger %s: url %q", t.Name, t.URL)
	}
	return t.validateFields()
}

// Dispatcher runs a set of triggers for one project env.
type Dispatcher struct {
	JS jetstream.JetStream
	// DeadLetterStream holds failed events on DeadLetterPrefix.{trigger}.
	DeadLetterStream string
	DeadLetterPrefix string
	Client           *http.Client
	Log              *slog.Logger
	// Tasks are the environment's queues. When a task finishes, its id stays
	// taken there for a while; without them it is free as soon as the queue
	// is asked again.
	Tasks tasks.Env

	mu      sync.Mutex
	running map[string]*runner
	resends map[string]*runner // by base trigger name
	budgets map[string]*budget // by trigger name
	metrics *metrics

	splitMu sync.RWMutex
	splits  map[string]*Split
}

// budget is what a trigger may take of its function on this replica. The
// deliveries of new events and those of events sent again share it.
type budget struct {
	inflight chan struct{}
	rate     float64
	limiter  *rate.Limiter // nil for no limit
}

// budget returns the trigger's; one with other settings replaces it.
func (d *Dispatcher) budget(t Trigger) *budget {
	if b := d.budgets[t.Name]; b != nil && cap(b.inflight) == t.Concurrency && b.rate == t.RateLimit {
		return b
	}
	b := &budget{inflight: make(chan struct{}, t.Concurrency), rate: t.RateLimit}
	if t.RateLimit > 0 {
		b.limiter = rate.NewLimiter(rate.Limit(t.RateLimit), max(1, int(t.RateLimit)))
	}
	if d.budgets == nil {
		d.budgets = map[string]*budget{}
	}
	d.budgets[t.Name] = b
	return b
}

type runner struct {
	t      Trigger
	cancel context.CancelFunc
	done   chan struct{}
}

// DeadLetterConfig is the dead letter stream: 14 days of failed events.
func DeadLetterConfig(name, prefix string, replicas int) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name: name, Subjects: []string{prefix + ".>"}, Storage: jetstream.FileStorage,
		Replicas: replicas, MaxAge: 14 * 24 * time.Hour, Duplicates: 2 * time.Minute,
	}
}

// Apply makes the running triggers match ts: new ones start, changed ones
// restart with the new config, missing ones stop. Durable consumers of
// removed triggers are deleted, so their position is forgotten.
func (d *Dispatcher) Apply(ctx context.Context, ts []Trigger) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.running == nil {
		d.running = map[string]*runner{}
	}
	if d.metrics == nil {
		d.metrics = newMetrics()
	}
	want := map[string]Trigger{}
	var errs []error
	for _, t := range ts {
		if err := t.validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		want[t.Name] = t.withDefaults()
	}
	// First, so that whatever a trigger's own consumer delivers and the
	// function fails on can be sent again.
	if d.DeadLetterStream != "" {
		errs = append(errs, d.applyResends(ctx, want))
	}
	for name, r := range d.running {
		if t, ok := want[name]; ok && equal(t, r.t) {
			continue
		}
		r.cancel()
		<-r.done
		delete(d.running, name)
		if _, keep := want[name]; !keep {
			if err := d.JS.DeleteConsumer(ctx, r.t.Stream, name); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
				errs = append(errs, fmt.Errorf("delete consumer %s: %w", name, err))
			}
		}
	}
	for name, t := range want {
		if _, ok := d.running[name]; ok {
			continue
		}
		r, err := d.start(t)
		if err != nil {
			errs = append(errs, fmt.Errorf("trigger %s: %w", name, err))
			continue
		}
		d.running[name] = r
	}
	return errors.Join(errs...)
}

// Stop stops every trigger and waits for in-flight deliveries.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, r := range d.running {
		r.cancel()
		<-r.done
		delete(d.running, name)
	}
	for name, r := range d.resends {
		r.cancel()
		<-r.done
		delete(d.resends, name)
	}
}

func equal(a, b Trigger) bool {
	return a.Base == b.Base && a.Stream == b.Stream && a.Filter == b.Filter && slices.Equal(a.Types, b.Types) && slices.Equal(a.Fields, b.Fields) && a.Path == b.Path && a.URL == b.URL &&
		a.MaxDeliver == b.MaxDeliver && slices.Equal(a.Backoff, b.Backoff) && a.Timeout == b.Timeout &&
		a.RetryAfterMax == b.RetryAfterMax && a.Concurrency == b.Concurrency &&
		a.MaxAckPending == b.MaxAckPending && a.Ordered == b.Ordered && a.StartAt.Equal(b.StartAt) &&
		a.Queue == b.Queue && a.RateLimit == b.RateLimit
}

func (d *Dispatcher) start(t Trigger) (*runner, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cc := jetstream.ConsumerConfig{
		Durable:       t.Name,
		FilterSubject: t.Filter,
		AckPolicy:     jetstream.AckExplicitPolicy,
		// AckWait only matters if a dispatcher dies mid-delivery: the HTTP
		// timeout is shorter, so a slow function is nak'd first.
		AckWait:       t.Timeout + ackGrace,
		MaxDeliver:    t.MaxDeliver,
		MaxAckPending: t.MaxAckPending,
		DeliverPolicy: jetstream.DeliverNewPolicy,
	}
	switch {
	case t.Queue != "":
		cc.DeliverPolicy = jetstream.DeliverAllPolicy // every waiting task
	case !t.StartAt.IsZero():
		cc.DeliverPolicy, cc.OptStartTime = jetstream.DeliverByStartTimePolicy, &t.StartAt
	}
	cons, err := d.JS.CreateOrUpdateConsumer(ctx, t.Stream, cc)
	if err != nil {
		// The start position cannot change on an existing consumer; keep its
		// position and update the rest.
		if strings.Contains(err.Error(), "deliver policy") || strings.Contains(err.Error(), "start time") {
			if info, ierr := d.JS.Consumer(ctx, t.Stream, t.Name); ierr == nil {
				old := info.CachedInfo().Config
				cc.DeliverPolicy, cc.OptStartTime, cc.OptStartSeq = old.DeliverPolicy, old.OptStartTime, old.OptStartSeq
				cons, err = d.JS.CreateOrUpdateConsumer(ctx, t.Stream, cc)
			}
		}
		if err != nil {
			cancel()
			return nil, err
		}
	}
	return d.consume(ctx, cancel, t, d.budget(t), cons, t.passes(), (*worker).handle)
}

// consume gives handle every message of a trigger's consumer, within the
// trigger's concurrency and rate, until ctx ends. A message that passes says no
// to, if it isn't nil, counts as done and takes nothing of either.
func (d *Dispatcher) consume(ctx context.Context, cancel context.CancelFunc, t Trigger, b *budget, cons jetstream.Consumer,
	passes func(jetstream.Msg) bool, handle func(*worker, context.Context, jetstream.Msg)) (*runner, error) {
	client := d.Client
	if client == nil {
		client = &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	w := &worker{t: t, d: d, client: client, log: log.With("trigger", t.Name), budget: b}
	cctx, err := cons.Consume(func(m jetstream.Msg) {
		if passes != nil && !passes(m) {
			_ = m.Ack()
			return
		}
		if b.limiter != nil {
			_ = b.limiter.Wait(ctx) // holds the pull loop; returns at once when stopping
		}
		b.inflight <- struct{}{} // backpressure: blocks the pull loop when full
		w.wg.Add(1)
		go func() {
			defer func() { <-b.inflight; w.wg.Done() }()
			handle(w, ctx, m)
		}()
	},
		commitlog.PullAtMost(d.JS, t.Concurrency),
		// After a consumer leader change the server forgets outstanding pulls
		// and the client notices only on a missed heartbeat; the defaults
		// stalled delivery for 30 s in the spike.
		jetstream.PullExpiry(5*time.Second),
		jetstream.PullHeartbeat(time.Second),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			w.log.WarnContext(ctx, "consume", "err", err)
		}))
	if err != nil {
		cancel()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		cctx.Drain()
		<-cctx.Closed()
		w.wg.Wait()
		close(done)
	}()
	return &runner{t: t, cancel: cancel, done: done}, nil
}

type worker struct {
	t      Trigger
	d      *Dispatcher
	client *http.Client
	log    *slog.Logger
	budget *budget
	wg     sync.WaitGroup
}

type outcome int

const (
	delivered outcome = iota
	retry
	permanent
)

func (o outcome) String() string {
	return [...]string{"delivered", "retry", "rejected"}[o]
}

func (w *worker) handle(ctx context.Context, m jetstream.Msg) {
	if subject.IsRestoredMark(m.Subject()) {
		_ = m.Ack()
		return
	}
	md, err := m.Metadata()
	if err != nil {
		w.log.ErrorContext(ctx, "metadata", "err", err)
		_ = m.Nak()
		return
	}
	raw := schedule.Stamp(m.Headers(), m.Data(), md.Sequence.Stream, md.Timestamp)
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil || ev.ID == "" || ev.Type == "" {
		w.deadLetter(ctx, m, raw, md, ReasonUnparseable, 0)
		return
	}
	if len(w.t.Types) > 0 && !slices.Contains(w.t.Types, ev.Type) {
		_ = m.Ack() // not for this trigger
		return
	}
	// A function reacting to this event would write hops+1, past the limit.
	if ev.Hops >= event.MaxHops {
		w.deadLetter(ctx, m, raw, md, ReasonTooManyHops, 0)
		return
	}

	sctx, res, status, ra, target, split := w.attempt(ctx, &ev, raw, md)
	// Mirror once per event, on its first attempt, so retries of the real
	// delivery do not multiply shadow deliveries.
	if split != nil && split.Traffic.Mirror && target == targetStable && md.NumDelivered == 1 {
		w.mirror(sctx, split, raw, md)
	}

	switch res {
	case delivered:
		w.finished(ctx, m)
		_ = m.Ack()
	case permanent:
		w.deadLetter(ctx, m, raw, md, ReasonRejected, status)
	case retry:
		n := int(md.NumDelivered)
		if n >= w.t.MaxDeliver {
			w.deadLetter(ctx, m, raw, md, ReasonRetriesExhausted, status)
			return
		}
		_ = m.NakWithDelay(w.t.delay(n, ra))
	}
}

// delay is the wait after failed attempt n, given the function's Retry-After.
func (t Trigger) delay(n int, retryAfter time.Duration) time.Duration {
	delay := t.Backoff[min(n-1, len(t.Backoff)-1)]
	if retryAfter > delay {
		delay = min(retryAfter, t.RetryAfterMax)
	}
	return delay
}

// attempt delivers an event once, to the revision that its key picks, with
// its span and metrics. The context it returns carries the span.
func (w *worker) attempt(ctx context.Context, ev *event.Event, raw []byte, md *jetstream.MsgMetadata) (
	sctx context.Context, res outcome, status int, retryAfter time.Duration, target string, split *Split) {
	parent := telemetry.FromTraceParent(ctx, ev.TraceParent)
	sctx, span := tracer.Start(parent, "dispatch.deliver", trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(attribute.String("flyerbase.trigger", w.t.base()), attribute.String("flyerbase.event_id", ev.ID),
			attribute.String("flyerbase.event_type", ev.Type), attribute.Int64("flyerbase.attempt", int64(md.NumDelivered))))
	key := ev.PartitionKey
	if key == "" {
		key = ev.Subject
	}
	if key == "" {
		key = ev.ID
	}
	u, target, split := w.route(key, ev)
	span.SetAttributes(attribute.String("flyerbase.target", target))
	start := time.Now()
	res, status, retryAfter, _ = w.deliver(sctx, u, raw, md, false)
	span.SetAttributes(attribute.Int("http.response.status_code", max(status, 0)), attribute.Bool("flyerbase.timed_out", status == statusTimedOut), attribute.String("flyerbase.outcome", res.String()))
	if res != delivered {
		span.SetStatus(codes.Error, res.String())
	}
	span.End()
	w.d.metrics.record(ctx, w.t.base(), target, res, time.Since(start))
	return sctx, res, status, retryAfter, target, split
}

// deliver POSTs the event as a binary-mode CloudEvent. For a dry run it
// also returns the answer, if it is a dry-run result event.
func (w *worker) deliver(ctx context.Context, url string, raw []byte, md *jetstream.MsgMetadata, dryRun bool) (outcome, int, time.Duration, []byte) {
	ctx, cancel := context.WithTimeout(ctx, w.t.Timeout)
	defer cancel()
	req, err := BinaryRequest(ctx, url, raw)
	if err != nil {
		return permanent, 0, 0, nil
	}
	if dryRun {
		req.Header.Set(DryRunHeader, "true")
	}
	if tp := telemetry.TraceParent(ctx); tp != "" {
		req.Header.Set("traceparent", tp) // this delivery's span, child of the writer's
	}
	req.Header.Set("Flyerbase-Delivery-Attempt", strconv.FormatUint(md.NumDelivered, 10))
	req.Header.Set("Flyerbase-Stream-Sequence", strconv.FormatUint(md.Sequence.Stream, 10))
	req.Header.Set("Flyerbase-Trigger", w.t.base())

	resp, err := w.client.Do(req)
	if err != nil {
		w.log.WarnContext(req.Context(), "deliver", "err", err, "attempt", md.NumDelivered)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return retry, statusTimedOut, 0, nil
		}
		return retry, 0, 0, nil
	}
	var answer []byte
	if dryRun && resp.Header.Get("Ce-Type") == DryRunResultType {
		answer, _ = io.ReadAll(io.LimitReader(resp.Body, maxDryRunAnswer+1))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return delivered, resp.StatusCode, 0, answer
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		var ra time.Duration
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			ra = time.Duration(s) * time.Second
		}
		return retry, resp.StatusCode, ra, nil
	default:
		return permanent, resp.StatusCode, 0, nil
	}
}

// BinaryRequest builds a CloudEvents 1.0 HTTP binary-mode request from a
// stored event: attributes and extensions as ce- headers, datacontenttype as
// Content-Type, data as the body.
func BinaryRequest(ctx context.Context, url string, raw []byte) (*http.Request, error) {
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &attrs); err != nil {
		return nil, err
	}
	var body []byte
	if v, ok := attrs["data"]; ok {
		body = v
		if ct := str(attrs["datacontenttype"]); ct != "" && !strings.Contains(ct, "json") {
			body = []byte(str(v)) // non-JSON data is stored as a JSON string
		}
	} else if v, ok := attrs["data_base64"]; ok {
		var b []byte
		if err := json.Unmarshal(v, &b); err != nil {
			return nil, err
		}
		body = b
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range attrs {
		switch k {
		case "data", "data_base64":
		case "datacontenttype":
			req.Header.Set("Content-Type", str(v))
		case "traceparent", "tracestate":
			req.Header.Set(k, str(v))
		default:
			req.Header.Set("ce-"+k, headerValue(v))
		}
	}
	return req, nil
}

func (w *worker) deadLetter(ctx context.Context, m jetstream.Msg, raw []byte, md *jetstream.MsgMetadata, reason string, status int) {
	w.log.WarnContext(ctx, "dead letter", "reason", reason, "status", status, "seq", md.Sequence.Stream, "attempts", md.NumDelivered)
	w.d.metrics.deadLetters.Add(ctx, 1, metric.WithAttributes(attribute.String("trigger", w.t.base()), attribute.String("reason", reason)))
	if w.d.DeadLetterStream != "" {
		ctx = context.WithoutCancel(ctx) // also while stopping: after the last attempt it doesn't come again
		out := nats.NewMsg(w.d.DeadLetterPrefix + "." + w.t.base())
		out.Data = raw // as the function got it: a schedule's firing has its id
		out.Header.Set(headerTrigger, w.t.base())
		out.Header.Set(headerReason, reason)
		w.t.setStatus(out.Header, status)
		out.Header.Set(headerAttempts, strconv.FormatUint(md.NumDelivered, 10))
		out.Header.Set(headerSourceStream, md.Stream)
		out.Header.Set(headerSourceSequence, strconv.FormatUint(md.Sequence.Stream, 10))
		out.Header.Set(nats.MsgIdHdr, fmt.Sprintf("%s-%d", w.t.Name, md.Sequence.Stream))
		if _, err := w.d.JS.PublishMsg(ctx, out); err != nil {
			w.log.ErrorContext(ctx, "dead letter publish", "err", err)
			_ = m.NakWithDelay(time.Second) // keep the event; try again
			return
		}
	}
	w.finished(ctx, m)
	_ = m.Term()
}

// finished says of a task that is about to leave its queue that it did. It
// comes before the acknowledgment: if the dispatcher dies in between, the task
// comes again while its id is still taken.
func (w *worker) finished(ctx context.Context, m jetstream.Msg) {
	if w.t.Queue == "" || w.d.Tasks.JS == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := w.d.Tasks.Finish(ctx, w.t.Queue, m.Headers(), m.Data()); err != nil {
		w.log.WarnContext(ctx, "keep the id of a finished task", "err", err)
	}
}

// headerValue renders a JSON attribute as header text: strings unquoted,
// numbers and booleans verbatim.
func headerValue(v json.RawMessage) string {
	if len(v) > 0 && v[0] == '"' {
		return str(v)
	}
	return string(v)
}

func str(v json.RawMessage) string {
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return ""
	}
	return s
}

type metrics struct {
	deliveries  metric.Int64Counter
	latency     metric.Float64Histogram
	deadLetters metric.Int64Counter
	comparisons metric.Int64Counter
}

func newMetrics() *metrics {
	d, _ := meter.Int64Counter("flyerbase.dispatch.deliveries", metric.WithDescription("delivery attempts by outcome"))
	l, _ := meter.Float64Histogram("flyerbase.dispatch.latency", metric.WithUnit("s"), metric.WithDescription("delivery attempt duration"),
		metric.WithExplicitBucketBoundaries(.01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300, 600))
	dl, _ := meter.Int64Counter("flyerbase.dispatch.dead_letters", metric.WithDescription("events dead-lettered by reason"))
	c, _ := meter.Int64Counter("flyerbase.dispatch.shadow_comparisons",
		metric.WithDescription("dry-run comparisons of stable and candidate by result"))
	return &metrics{deliveries: d, latency: l, deadLetters: dl, comparisons: c}
}

// record counts one delivery attempt. target is default, or stable,
// candidate or shadow during a rollout, so checks can compare revisions.
func (m *metrics) record(ctx context.Context, trigger, target string, o outcome, d time.Duration) {
	attrs := metric.WithAttributes(attribute.String("trigger", trigger), attribute.String("target", target),
		attribute.String("outcome", o.String()))
	m.deliveries.Add(ctx, 1, attrs)
	m.latency.Record(ctx, d.Seconds(), attrs)
}
