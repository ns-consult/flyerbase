// Package realtime is the realtime gateway: listeners over the commit log
// (ADR-0010).
//
// A listener names a query or one document. The gateway sends a snapshot
// from the projection at a known log sequence, then reads the log after
// that sequence and sends each change that enters, stays in or leaves the
// listener's view. Whether a document is in view is decided from the
// event's old and new data, with the query matched in memory
// (query.Match) and the rules asked about each version, so the gateway
// keeps no state between events and any replica can resume any listener.
//
// The protocol is server-sent events. Every event's id is a log sequence,
// which is the resume token: a client that reconnects with Last-Event-ID
// continues from there without a new snapshot while the stream still
// holds that range.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var listeners, _ = otel.Meter("github.com/ns-consult/flyerbase/realtime").
	Int64UpDownCounter("flyerbase.realtime.listeners", metric.WithDescription("Open listeners"))

// Gateway serves listeners for one database.
type Gateway struct {
	API   *dataapi.API
	JS    jetstream.JetStream
	Scope subject.Scope
	// Heartbeat is how often an idle stream gets a sync event. Default 15 s.
	Heartbeat time.Duration
	// MaxDuration closes a listener after this long, so that clients
	// reconnect with a fresh token. Default 1 h.
	MaxDuration time.Duration
	Logger      *slog.Logger
}

// Change kinds, as in Firestore's DocumentChange.
const (
	Added    = "added"
	Modified = "modified"
	Removed  = "removed"
)

// Change is one document entering, changing in or leaving a view.
type Change struct {
	Type          string         `json:"type"`
	Path          string         `json:"path"`
	Data          map[string]any `json:"data,omitempty"`
	Version       uint64         `json:"version"`
	EventID       string         `json:"eventId"`
	TransactionID string         `json:"transactionId,omitempty"`
}

// Snapshot is the initial state of a listener.
type Snapshot struct {
	Documents []dataapi.Doc `json:"documents"`
	// ReadAt is the log sequence the snapshot is consistent with; changes
	// follow from the next sequence.
	ReadAt     uint64 `json:"readAt"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// Handler serves GET /v1/listen.
//
//	GET /v1/listen?query={json}   a structured query, as POST /v1/query takes
//	GET /v1/listen?doc=posts/p1   one document
//
// Last-Event-ID (or ?resumeAfter=N) resumes after a log sequence.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/listen", g.serve)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return mux
}

// view decides whether a version of a document is in the listener's view.
type view struct {
	match  func(path string, data map[string]any) bool
	action string // the rule that decides visibility: get or list
	rctx   map[string]any
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := g.API.Authenticate(r)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	resume, err := resumeToken(r)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	var (
		filter string
		v      view
		snap   func() (Snapshot, error)
	)
	qs := r.URL.Query()
	switch {
	case qs.Get("doc") != "" && qs.Get("query") == "":
		docPath := strings.Trim(qs.Get("doc"), "/")
		if n := len(strings.Split(docPath, "/")); n%2 != 0 {
			err = fmt.Errorf("%w: %q is not a document path", dataapi.ErrBadInput, docPath)
			break
		}
		filter, err = g.Scope.Document(docPath)
		v = view{match: func(path string, data map[string]any) bool { return path == docPath && data != nil }, action: "get"}
		snap = func() (Snapshot, error) { return g.docSnapshot(ctx, p, docPath) }
	case qs.Get("query") != "" && qs.Get("doc") == "":
		var q query.Query
		dec := json.NewDecoder(strings.NewReader(qs.Get("query")))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&q); err != nil {
			err = fmt.Errorf("%w: query: %w", dataapi.ErrBadInput, err)
			break
		}
		if q, err = q.Normalize(); err != nil {
			break
		}
		filter, err = g.Scope.DocumentPattern(q.Collection + "/{id}")
		v = view{
			match:  func(_ string, data map[string]any) bool { return query.Match(q, data) },
			action: "list",
			rctx:   map[string]any{"limit": q.Limit},
		}
		snap = func() (Snapshot, error) {
			res, err := g.API.Query(ctx, p, dataapi.QueryRequest{Query: q})
			return Snapshot{Documents: res.Documents, ReadAt: res.ReadAt, NextCursor: res.NextCursor}, err
		}
	default:
		err = fmt.Errorf("%w: give either doc or query", dataapi.ErrBadInput)
	}
	if errors.Is(err, subject.ErrInvalid) {
		err = fmt.Errorf("%w: %w", dataapi.ErrBadInput, err)
	}
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}

	// Resume from the token if the stream still holds what follows it;
	// otherwise start over with a snapshot.
	start := uint64(0)
	if resume > 0 {
		if first, err := g.firstSeq(ctx); err == nil && first <= resume+1 {
			start = resume + 1
		}
	}
	var s Snapshot
	fresh := start == 0
	if fresh {
		if s, err = snap(); err != nil {
			dataapi.WriteError(w, err)
			return
		}
		start = s.ReadAt + 1
	}

	cons, err := g.JS.OrderedConsumer(ctx, g.Scope.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter},
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    start,
	})
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	sse := &sseWriter{w: w, fl: fl}
	if fresh {
		sse.send("snapshot", s.ReadAt, s)
	}
	attrs := metric.WithAttributes(attribute.String("stream", g.Scope.Stream()))
	listeners.Add(ctx, 1, attrs)
	defer listeners.Add(context.WithoutCancel(ctx), -1, attrs)

	g.follow(ctx, sse, cons, p, v, start-1)
}

// follow streams changes until the client goes away, the ruleset changes
// or the listener reaches its maximum duration.
func (g *Gateway) follow(ctx context.Context, sse *sseWriter, cons jetstream.Consumer, p dataapi.Principal, v view, pos uint64) {
	log := g.Logger
	if log == nil {
		log = slog.Default()
	}
	hb, maxDur := g.Heartbeat, g.MaxDuration
	if hb == 0 {
		hb = 15 * time.Second
	}
	if maxDur == 0 {
		maxDur = time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, maxDur)
	defer cancel()

	msgs := make(chan jetstream.Msg, 64)
	cc, err := cons.Consume(func(m jetstream.Msg) {
		select {
		case msgs <- m:
		case <-ctx.Done():
		}
	})
	if err != nil {
		sse.send("error", pos, map[string]string{"error": err.Error()})
		return
	}
	defer cc.Stop()

	tick := time.NewTicker(hb)
	defer tick.Stop()
	revision := ""
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				sse.send("expired", pos, map[string]any{"resumeAfter": pos})
			}
			return
		case <-tick.C:
			sse.send("sync", pos, map[string]any{"position": pos})
		case m := <-msgs:
			md, err := m.Metadata()
			if err != nil {
				continue
			}
			pos = md.Sequence.Stream
			ch, rev, err := g.change(ctx, p, v, m, pos)
			if err != nil {
				log.WarnContext(ctx, "realtime: skipping event", "seq", pos, "err", err)
				continue
			}
			if rev != "" {
				if revision != "" && rev != revision {
					// The rules changed: what is in view may have changed for
					// documents that did not. Start over.
					sse.send("reset", pos, map[string]any{"reason": "ruleset changed", "rulesetRevision": rev})
					return
				}
				revision = rev
			}
			if ch != nil {
				sse.send("change", pos, ch)
			}
		}
	}
}

// change works out what one log event means to the listener, or nil.
func (g *Gateway) change(ctx context.Context, p dataapi.Principal, v view, m jetstream.Msg, seq uint64) (*Change, string, error) {
	_, path, err := subject.ParseDocument(m.Subject())
	if err != nil {
		return nil, "", err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data(), &ev); err != nil {
		return nil, "", err
	}
	var dd event.DocumentData
	if len(ev.Data) > 0 {
		if err := json.Unmarshal(ev.Data, &dd); err != nil {
			return nil, "", err
		}
	}
	newData := dd.New
	if ev.Type == event.DocumentDeleted {
		newData = nil
	}
	var rev string
	inView := func(data map[string]any) (bool, error) {
		if !v.match(path, data) {
			return false, nil
		}
		r, ok, err := g.API.Allowed(ctx, p, v.action, path, data, v.rctx)
		if r != "" {
			rev = r
		}
		return ok, err
	}
	was, err := inView(dd.Old)
	if err != nil {
		return nil, "", err
	}
	is, err := inView(newData)
	if err != nil {
		return nil, "", err
	}
	c := &Change{Path: path, Version: seq, EventID: ev.ID, TransactionID: ev.TransactionID}
	switch {
	case is && was:
		c.Type, c.Data = Modified, newData
	case is:
		c.Type, c.Data = Added, newData
	case was:
		c.Type = Removed
	default:
		return nil, rev, nil
	}
	return c, rev, nil
}

func (g *Gateway) docSnapshot(ctx context.Context, p dataapi.Principal, docPath string) (Snapshot, error) {
	// Read the applied sequence first: the document is at least that new,
	// so changes from there on can only repeat it, never skip one.
	readAt, err := g.API.Store.LiveApplied(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	d, err := g.API.Get(ctx, p, docPath, 0)
	switch {
	case errors.Is(err, dataapi.ErrNotFound):
		return Snapshot{Documents: []dataapi.Doc{}, ReadAt: readAt}, nil
	case err != nil:
		return Snapshot{}, err
	}
	// The projection had applied at least d.Version when it served d, and the
	// listener follows only this document, so it can start right after it.
	return Snapshot{Documents: []dataapi.Doc{d}, ReadAt: max(readAt, d.Version)}, nil
}

func (g *Gateway) firstSeq(ctx context.Context) (uint64, error) {
	s, err := g.JS.Stream(ctx, g.Scope.Stream())
	if err != nil {
		return 0, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.FirstSeq, nil
}

func resumeToken(r *http.Request) (uint64, error) {
	tok := r.Header.Get("Last-Event-ID")
	if tok == "" {
		tok = r.URL.Query().Get("resumeAfter")
	}
	if tok == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(tok, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: bad resume token %q", dataapi.ErrBadInput, tok)
	}
	return n, nil
}

type sseWriter struct {
	w  http.ResponseWriter
	fl http.Flusher
}

func (s *sseWriter) send(kind string, id uint64, v any) {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(s.w, "id: %d\nevent: %s\ndata: %s\n\n", id, kind, b)
	s.fl.Flush()
}
