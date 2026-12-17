// Command dispatcher is the "thin dispatcher" side of spike #9: it binds
// JetStream pull consumers on the commit log directly to function URLs.
//
// Each trigger is one durable consumer whose FilterSubject is the compiled
// path pattern (posts/{id} -> fb.acme.prod.db.default.doc.posts.*), so the
// NATS server does the path matching. The dispatcher checks the event type,
// delivers the event as a binary-mode CloudEvent over HTTP, and acks, retries
// with backoff, or dead-letters according to the response.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// MaxHops mirrors event.MaxHops: deliveries stop once a chain is this deep.
const MaxHops = 16

type Config struct {
	NATS     string    `json:"nats"`
	Stream   string    `json:"stream"`
	DLQ      string    `json:"dlqStream"` // stream for dead letters, subjects fbdlq.>
	Triggers []Trigger `json:"triggers"`
}

type Trigger struct {
	Name        string   `json:"name"`
	Filter      string   `json:"filter"` // NATS subject filter
	Types       []string `json:"types"`  // CloudEvents types, empty = all
	Target      string   `json:"target"`
	MaxDeliver  int      `json:"maxDeliver"`
	Backoff     []string `json:"backoff"`     // delay before retry n (last one repeats)
	Timeout     string   `json:"timeout"`     // per-delivery HTTP timeout, also AckWait
	Concurrency int      `json:"concurrency"` // in-flight deliveries
	Ordered     bool     `json:"ordered"`     // one in flight per consumer: strict log order
	RetryAfter  string   `json:"retryAfterMax"`
	// MaxAckPending caps in-flight events across all dispatcher replicas, so
	// it is the function's total concurrency budget. Defaults to Concurrency.
	MaxAckPending int `json:"maxAckPending"`
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfgPath := os.Getenv("DISPATCHER_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/dispatcher/config.json"
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		log.Error("read config", "err", err)
		os.Exit(1)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		log.Error("parse config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	nc, err := nats.Connect(cfg.NATS, nats.Name("flyerbase-dispatcher"), nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) { log.Warn("nats disconnected", "err", err) }),
		nats.ReconnectHandler(func(c *nats.Conn) { log.Info("nats reconnected", "url", c.ConnectedUrl()) }))
	if err != nil {
		log.Error("connect", "err", err)
		os.Exit(1)
	}
	defer nc.Drain()
	js, err := jetstream.New(nc)
	if err != nil {
		log.Error("jetstream", "err", err)
		os.Exit(1)
	}
	if cfg.DLQ != "" {
		if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name: cfg.DLQ, Subjects: []string{"fbdlq.>"}, Storage: jetstream.FileStorage,
			Replicas: 3, MaxAge: 14 * 24 * time.Hour,
		}); err != nil {
			log.Error("dlq stream", "err", err)
			os.Exit(1)
		}
	}

	var wg sync.WaitGroup
	for _, t := range cfg.Triggers {
		d, err := newDispatch(ctx, js, cfg, t, log.With("trigger", t.Name))
		if err != nil {
			log.Error("trigger", "trigger", t.Name, "err", err)
			os.Exit(1)
		}
		wg.Add(1)
		go func() { defer wg.Done(); d.run(ctx) }()
	}
	go http.ListenAndServe(":8080", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if nc.Status() != nats.CONNECTED {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	log.Info("dispatcher started", "triggers", len(cfg.Triggers))
	<-ctx.Done()
	wg.Wait()
}

type dispatch struct {
	t        Trigger
	js       jetstream.JetStream
	cons     jetstream.Consumer
	types    map[string]bool
	backoff  []time.Duration
	timeout  time.Duration
	raMax    time.Duration
	dlq      bool
	client   *http.Client
	log      *slog.Logger
	inflight chan struct{}
}

func newDispatch(ctx context.Context, js jetstream.JetStream, cfg Config, t Trigger, log *slog.Logger) (*dispatch, error) {
	d := &dispatch{t: t, js: js, log: log, types: map[string]bool{}, dlq: cfg.DLQ != ""}
	for _, ty := range t.Types {
		d.types[ty] = true
	}
	if t.MaxDeliver == 0 {
		t.MaxDeliver = 5
		d.t.MaxDeliver = 5
	}
	for _, b := range append([]string{}, t.Backoff...) {
		v, err := time.ParseDuration(b)
		if err != nil {
			return nil, err
		}
		d.backoff = append(d.backoff, v)
	}
	if len(d.backoff) == 0 {
		d.backoff = []time.Duration{time.Second}
	}
	d.timeout = 30 * time.Second
	if t.Timeout != "" {
		v, err := time.ParseDuration(t.Timeout)
		if err != nil {
			return nil, err
		}
		d.timeout = v
	}
	d.raMax = 30 * time.Second
	if t.RetryAfter != "" {
		v, err := time.ParseDuration(t.RetryAfter)
		if err != nil {
			return nil, err
		}
		d.raMax = v
	}
	conc := t.Concurrency
	if conc <= 0 {
		conc = 20
	}
	if t.Ordered {
		conc = 1
	}
	d.inflight = make(chan struct{}, conc)
	maxAck := t.MaxAckPending
	if maxAck <= 0 || t.Ordered {
		maxAck = conc
	}
	d.client = &http.Client{Timeout: d.timeout}

	cc := jetstream.ConsumerConfig{
		Durable:       t.Name,
		FilterSubject: t.Filter,
		AckPolicy:     jetstream.AckExplicitPolicy,
		// AckWait is a safety net for a crashed dispatcher; the HTTP timeout
		// is shorter, so a slow function is nak'd before AckWait expires.
		AckWait:       d.timeout + 5*time.Second,
		MaxDeliver:    t.MaxDeliver,
		MaxAckPending: maxAck,
		DeliverPolicy: jetstream.DeliverNewPolicy,
	}
	cons, err := js.CreateOrUpdateConsumer(ctx, cfg.Stream, cc)
	if err != nil {
		return nil, err
	}
	d.cons = cons
	return d, nil
}

func (d *dispatch) run(ctx context.Context) {
	cc, err := d.cons.Consume(func(m jetstream.Msg) {
		d.inflight <- struct{}{} // backpressure: blocks the pull loop when full
		go func() {
			defer func() { <-d.inflight }()
			d.handle(ctx, m)
		}()
	},
		jetstream.PullMaxMessages(cap(d.inflight)),
		// Short pull expiry and heartbeat: after a consumer leader change the
		// server forgets outstanding pulls, and the client only notices when a
		// heartbeat is missed. The defaults (30s expiry) stalled delivery for
		// up to 30s in the step-down test; these bound it to about 2s.
		jetstream.PullExpiry(5*time.Second),
		jetstream.PullHeartbeat(time.Second),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			d.log.Warn("consume", "err", err)
		}))
	if err != nil {
		d.log.Error("consume", "err", err)
		return
	}
	<-ctx.Done()
	cc.Drain()
}

// outcome of one delivery attempt
type outcome int

const (
	ok outcome = iota
	retry
	permanent
)

func (d *dispatch) handle(ctx context.Context, m jetstream.Msg) {
	md, err := m.Metadata()
	if err != nil {
		d.log.Error("metadata", "err", err)
		_ = m.Nak()
		return
	}
	var attrs map[string]json.RawMessage
	if err := json.Unmarshal(m.Data(), &attrs); err != nil {
		d.deadLetter(ctx, m, md, "unparseable", 0)
		return
	}
	typ := str(attrs["type"])
	if len(d.types) > 0 && !d.types[typ] {
		_ = m.Ack() // not for this trigger
		return
	}
	if h, _ := strconv.Atoi(raw(attrs["hops"])); h > MaxHops {
		d.deadLetter(ctx, m, md, "too-many-hops", 0)
		return
	}

	res, status, ra := d.deliver(ctx, attrs, md)
	switch res {
	case ok:
		_ = m.Ack()
	case permanent:
		d.deadLetter(ctx, m, md, "rejected", status)
	case retry:
		n := int(md.NumDelivered)
		if n >= d.t.MaxDeliver {
			d.deadLetter(ctx, m, md, "retries-exhausted", status)
			return
		}
		delay := d.backoff[min(n-1, len(d.backoff)-1)]
		if ra > delay {
			delay = min(ra, d.raMax)
		}
		_ = m.NakWithDelay(delay)
	}
}

// deliver POSTs the event as a binary-mode CloudEvent (HTTP protocol binding).
func (d *dispatch) deliver(ctx context.Context, attrs map[string]json.RawMessage, md *jetstream.MsgMetadata) (outcome, int, time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	var body []byte
	if v, has := attrs["data"]; has {
		body = v
		if ct := str(attrs["datacontenttype"]); ct != "" && !strings.Contains(ct, "json") {
			body = []byte(str(v)) // non-JSON data is carried as a JSON string
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.t.Target, bytes.NewReader(body))
	if err != nil {
		return permanent, 0, 0
	}
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch k {
		case "data", "data_base64":
		case "datacontenttype":
			req.Header.Set("Content-Type", str(attrs[k]))
		default:
			req.Header.Set("ce-"+k, raw(attrs[k]))
		}
	}
	if tp := str(attrs["traceparent"]); tp != "" {
		req.Header.Set("traceparent", tp)
	}
	// Delivery metadata, so a function can tell a retry from a first attempt.
	req.Header.Set("Flyerbase-Delivery-Attempt", strconv.FormatUint(md.NumDelivered, 10))
	req.Header.Set("Flyerbase-Stream-Sequence", strconv.FormatUint(md.Sequence.Stream, 10))

	resp, err := d.client.Do(req)
	if err != nil {
		d.log.Warn("deliver", "err", err, "attempt", md.NumDelivered)
		return retry, 0, 0
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return ok, resp.StatusCode, 0
	case resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500:
		var ra time.Duration
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			ra = time.Duration(s) * time.Second
		}
		return retry, resp.StatusCode, ra
	default:
		return permanent, resp.StatusCode, 0
	}
}

func (d *dispatch) deadLetter(ctx context.Context, m jetstream.Msg, md *jetstream.MsgMetadata, reason string, status int) {
	d.log.Warn("dead letter", "reason", reason, "status", status, "seq", md.Sequence.Stream, "attempts", md.NumDelivered)
	if d.dlq {
		out := nats.NewMsg("fbdlq." + d.t.Name)
		out.Data = m.Data()
		out.Header.Set("Flyerbase-Trigger", d.t.Name)
		out.Header.Set("Flyerbase-Reason", reason)
		out.Header.Set("Flyerbase-Status", strconv.Itoa(status))
		out.Header.Set("Flyerbase-Attempts", strconv.FormatUint(md.NumDelivered, 10))
		out.Header.Set("Flyerbase-Source-Stream", md.Stream)
		out.Header.Set("Flyerbase-Source-Sequence", strconv.FormatUint(md.Sequence.Stream, 10))
		out.Header.Set(nats.MsgIdHdr, fmt.Sprintf("%s-%d", d.t.Name, md.Sequence.Stream))
		if _, err := d.js.PublishMsg(ctx, out); err != nil {
			d.log.Error("dlq publish", "err", err)
			_ = m.NakWithDelay(time.Second) // keep it; try again
			return
		}
	}
	_ = m.Term()
}

// raw returns a JSON value as header text: strings unquoted, others verbatim.
func raw(v json.RawMessage) string {
	if s := str(v); s != "" || (len(v) > 0 && v[0] == '"') {
		return s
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
