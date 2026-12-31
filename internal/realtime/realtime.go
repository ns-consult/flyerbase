// Package realtime is the realtime gateway: listeners over the commit log
// (ADR-0010).
//
// A listener names a query or one document. The gateway sends a snapshot
// from the projection at a known log sequence, then reads the log after
// that sequence and sends each change that enters, stays in or leaves the
// listener's view. Whether a document is in view is decided from the
// event's new data, with the query matched in memory (query.Match) and the
// rules asked about it.
//
// The gateway keeps each listener's view: for a query, the window of up to
// limit documents in query order. Documents that fall out of the window
// are removed and the window is refilled from the projection. When the
// rules change, the view is read again and the difference sent, so
// listeners stay open.
//
// The protocol is server-sent events. Every event's id is a log sequence,
// which is the resume token: a client that reconnects with Last-Event-ID
// continues from there without a new snapshot if nothing it listens to
// changed in between.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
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
	// OriginPatterns limits which page origins may open a WebSocket
	// (host patterns, as coder/websocket takes them). Empty allows any.
	OriginPatterns []string
	// Users, if set with API.Live, tells the gateway when a user's roles
	// or disabled flag change (internal/liveauth). Their open listeners are
	// then authorized again, as on a token refresh, or closed for a user who
	// was disabled or deleted.
	Users UserChanges
	// MaxTargets bounds listeners per WebSocket connection. Default 100.
	MaxTargets int
	// Buffer is how many recent document events the gateway keeps for its
	// listeners to read. Default 10000.
	Buffer int
	// MaxDocuments is how many documents a listener with documents=all may
	// hold. Default 10000.
	MaxDocuments int

	endMu sync.Mutex
	over  chan struct{} // closed by End
	ended bool
	conns sync.WaitGroup // open streams and WebSocket connections

	hubMu sync.Mutex
	hubs  map[int]*hub // by shard; 0 for an unsharded database

	liveMu sync.Mutex
	live   map[*listener]struct{}
}

// RulesChanged re-reads every open listener under the rules that decide
// now, and waits until each has done so. A listener the new rules refuse
// ends with permission denied. Restoring access later does not revive it.
func (g *Gateway) RulesChanged() {
	g.liveMu.Lock()
	ls := make([]*listener, 0, len(g.live))
	for l := range g.live {
		ls = append(ls, l)
	}
	g.liveMu.Unlock()
	var wg sync.WaitGroup
	for _, l := range ls {
		done := make(chan struct{})
		select {
		case l.rules <- done:
			wg.Add(1)
			go func(l *listener, done chan struct{}) {
				defer wg.Done()
				select {
				case <-done:
				case <-l.gone:
				}
			}(l, done)
		case <-l.gone:
		}
	}
	wg.Wait()
}

func (g *Gateway) watchRules(l *listener) {
	g.liveMu.Lock()
	defer g.liveMu.Unlock()
	if g.live == nil {
		g.live = map[*listener]struct{}{}
	}
	g.live[l] = struct{}{}
}

func (g *Gateway) unwatchRules(l *listener) {
	g.liveMu.Lock()
	delete(g.live, l)
	g.liveMu.Unlock()
	select {
	case <-l.gone:
	default:
		close(l.gone)
	}
}

// UserChanges reports changes to users in the identity stream.
type UserChanges interface {
	// Subscribe calls fn, which must not block, with the id of each user
	// whose roles or disabled flag changed, until cancel is called.
	Subscribe(fn func(uid string)) (cancel func())
}

// reauth is a new principal for open listeners, or err when the caller
// may no longer listen at all.
type reauth struct {
	p   dataapi.Principal
	err error
}

// push hands r to a listener, replacing one it has not taken yet.
func push(ch chan reauth, r reauth) {
	for {
		select {
		case ch <- r:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// watchUsers calls fn with the id of each user whose roles or disabled flag
// changed. A change made before it returns may have been missed, so the
// caller applies the live roles (caller.ApplyLive) once more afterwards.
func (g *Gateway) watchUsers(fn func(uid string)) (stop func()) {
	if g.Users == nil || g.API.Live == nil {
		return func() {}
	}
	return g.Users.Subscribe(fn)
}

// Change kinds, as in Firestore's DocumentChange.
const (
	Added    = "added"
	Modified = "modified"
	Removed  = "removed"
)

// Change is one document entering, changing in or leaving a view.
type Change struct {
	Type string `json:"type"`
	Path string `json:"path"`
	// Data is the document's fields, {} for one without any; a removal has none.
	Data map[string]any `json:"data,omitzero"`
	// Types names the values that are not plain JSON (ADR-0016).
	Types         map[string]string `json:"types,omitempty"`
	Version       uint64            `json:"version"`
	CreateTime    *time.Time        `json:"createTime,omitempty"`
	UpdateTime    *time.Time        `json:"updateTime,omitempty"`
	EventID       string            `json:"eventId"`
	TransactionID string            `json:"transactionId,omitempty"`
	// NewIndex is the document's position in the view after the change,
	// -1 for a removal. To apply one step's changes, take every changed
	// document out of the view, then insert the rest at NewIndex in order.
	NewIndex int `json:"newIndex"`
	// More is set on every change of a step (an event, or an atomic
	// batch) but the last, so a client can apply them together.
	More bool `json:"more,omitempty"`
}

// Snapshot is the initial state of a listener.
type Snapshot struct {
	Documents []dataapi.Doc `json:"documents"`
	// ReadAt is the log sequence the snapshot is consistent with; changes
	// follow from the next sequence.
	ReadAt     uint64 `json:"readAt"`
	NextCursor string `json:"nextCursor,omitempty"`
	// Positions is set for a query listener on a sharded database: each
	// shard's log sequence the snapshot is consistent with. ReadAt is then
	// the conservative min(Positions) * shards (ADR-0013).
	Positions []uint64 `json:"positions,omitempty"`
}

// DocumentsHeader is "all" on the answer to a listen with documents=all.
const DocumentsHeader = "X-Flyerbase-Documents"

func (g *Gateway) maxDocuments() int {
	if g.MaxDocuments == 0 {
		return 10000
	}
	return g.MaxDocuments
}

// Handler serves the gateway's endpoints.
//
//	GET /v1/listen?query={json}   SSE: a structured query, as POST /v1/query takes
//	GET /v1/listen?doc=posts/p1   SSE: one document
//	  &documents=all              every match of the query, up to MaxDocuments
//	  &sync=progress              also a sync each time the log moves past it
//	GET /v1/connect               WebSocket: many listeners, in-band tokens
//
// For SSE, Last-Event-ID (or ?resumeAfter=N) resumes after a log sequence.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/listen", g.serve)
	mux.HandleFunc("GET /v1/connect", g.connect)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return mux
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	over, leave, ok := g.enter(w)
	if !ok {
		return
	}
	defer leave()
	ctx := r.Context()
	auth, exp, err := g.API.AuthenticateExpires(r)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	// Follow the user from here on, not from when the listener is open: a
	// change while the snapshot is read waits in updates until follow takes
	// it. One between the authentication and here is picked up by applying
	// the live roles again.
	updates := make(chan reauth, 1)
	defer g.watchUsers(func(uid string) {
		if auth.Concerns(uid) {
			np, err := caller.ApplyLive(g.API.Live, auth)
			push(updates, reauth{p: np, err: err})
		}
	})()
	p, err := caller.ApplyLive(g.API.Live, auth)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	resume := resumeToken(r)
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	qs := r.URL.Query()
	l, err := newListener(g, p, qs.Get("doc"), qs.Get("query"), qs.Get("documents"))
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	l.progressSync = qs.Get("sync") == "progress"
	// Firestore document listeners ask imported rules about a missing
	// document, as GET ?missing=rules does. Data API listeners omit it.
	l.askMissing = l.docPath != "" && qs.Get("missing") == "rules"
	g.watchRules(l)
	defer g.unwatchRules(l)
	switch qs.Get("consistency") {
	case "", "eventual":
	case dataapi.ConsistencyStrong:
		// The snapshot includes every write committed before the listen,
		// as a Firestore listen does: a client that commits and then
		// reads through a listener sees its own write.
		if err := g.API.WaitStrong(ctx, l.docPath); err != nil {
			dataapi.WriteError(w, err)
			return
		}
	default:
		dataapi.WriteError(w, fmt.Errorf("%w: consistency must be \"eventual\" or \"strong\"", dataapi.ErrBadInput))
		return
	}
	s, start, fresh, err := g.open(ctx, l, resume)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	if l.maxDocs > 0 {
		// A gateway from before documents=all ignores it and serves a
		// page: this tells the client which one it has.
		w.Header().Set(DocumentsHeader, "all")
	}
	w.WriteHeader(http.StatusOK)
	sse := &sseWriter{w: w, fl: fl}
	if fresh {
		sse.send("snapshot", start, s)
	} else {
		// A resume that missed nothing: say so at once, as the WebSocket
		// does, so the client knows it is current without waiting for a
		// change or the next heartbeat.
		sse.send("sync", start, start.sync())
	}
	attrs := metric.WithAttributes(attribute.String("stream", g.Scope.Stream()))
	listeners.Add(ctx, 1, attrs)
	defer listeners.Add(context.WithoutCancel(ctx), -1, attrs)

	maxDur := g.MaxDuration
	if maxDur == 0 {
		maxDur = time.Hour
	}
	// The listener ends when its token does, so the client reconnects
	// with a fresh one, as a WebSocket does.
	if !exp.IsZero() {
		maxDur = min(maxDur, max(time.Until(exp), time.Millisecond))
	}
	g.follow(ctx, sse, l, start, maxDur, updates, over)
}

// feed sends the events after pos on the listener's subjects to msgs,
// from the gateway's shared buffer, or from a consumer of the listener's
// own when the buffer no longer reaches back to pos. pos and the sequences
// sent are the listener's positions (on a sharded database, its shard's
// API versions); the hub works in the stream's own sequences.
func (g *Gateway) feed(ctx context.Context, l *listener, at position, steps chan<- step) error {
	if at.vec != nil {
		// A query listener on a sharded database: one feed per shard,
		// each turning its sequences into the shard's API versions.
		for k, sh := range l.shardList() {
			filter, _ := sh.Rebase(l.filter)
			n, k := uint64(len(at.vec)), uint64(k)
			if err := g.feedStream(ctx, sh, filter, at.vec[k], func(seq uint64) uint64 { return seq*n + k }, steps); err != nil {
				return err
			}
		}
		return nil
	}
	pos, err := l.toLog(at.n)
	if err != nil {
		return err
	}
	return g.feedStream(ctx, l.sh, l.filter, pos, l.toAPI, steps)
}

// feedStream feeds the events after sequence pos of one stream (the
// database's when sh is zero, else the shard's) on filter to steps, as the
// positions toAPI gives.
func (g *Gateway) feedStream(ctx context.Context, sh subject.Shard, filter string, pos uint64, toAPI func(uint64) uint64, steps chan<- step) error {
	h, err := g.hub(sh)
	if err != nil {
		return err
	}
	send := func(s step) bool {
		out := step{pos: toAPI(s.pos)}
		for _, m := range s.events {
			m.seq = toAPI(m.seq)
			out.events = append(out.events, m)
		}
		select {
		case steps <- out:
			return true
		case <-ctx.Done():
			return false
		}
	}
	go func() {
		for {
			ss, err := h.wait(ctx, pos, filter)
			if errors.Is(err, errTooOld) {
				err := g.readLog(ctx, sh, pos+1, func(ms []logMsg) {
					if s := (step{events: ms, pos: ms[len(ms)-1].seq}).on(filter, pos); len(s.events) > 0 {
						send(s)
					}
				})
				if err != nil {
					g.logger().WarnContext(ctx, "realtime: catch-up consumer", "err", err)
				}
				return
			}
			if err != nil {
				return
			}
			for _, s := range ss {
				if !send(s) {
					return
				}
				pos = s.pos
			}
		}
	}()
	return nil
}

// hub returns the gateway's shared reader of a stream (the database's when
// sh is zero, else shard sh's), starting it on first use.
func (g *Gateway) hub(sh subject.Shard) (*hub, error) {
	g.hubMu.Lock()
	defer g.hubMu.Unlock()
	if h := g.hubs[sh.K]; h != nil {
		return h, nil
	}
	n := g.Buffer
	if n == 0 {
		n = 10000
	}
	h, err := startHub(g, n, sh)
	if err != nil {
		return nil, err
	}
	if g.hubs == nil {
		g.hubs = map[int]*hub{}
	}
	g.hubs[sh.K] = h
	return h, nil
}

// closeWait is how long Close waits for connections to end.
const closeWait = 5 * time.Second

// enter counts a new stream or connection in, and answers for it when the
// gateway has ended. over is closed when it ends; call leave at the end.
func (g *Gateway) enter(w http.ResponseWriter) (over <-chan struct{}, leave func(), ok bool) {
	g.endMu.Lock()
	defer g.endMu.Unlock()
	if g.ended {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "this gateway is stopping; connect again", http.StatusServiceUnavailable)
		return nil, nil, false
	}
	if g.over == nil {
		g.over = make(chan struct{})
	}
	g.conns.Add(1)
	return g.over, g.conns.Done, true
}

// End ends every open stream and connection, for a gateway that is about to
// stop, and refuses new ones. Clients connect again and resume where they
// were: a stream ends as it does when its time is up, and a WebSocket with
// the close code 1001 (going away).
func (g *Gateway) End() {
	g.endMu.Lock()
	defer g.endMu.Unlock()
	if g.ended {
		return
	}
	g.ended = true
	if g.over != nil {
		close(g.over)
	}
}

// Close stops the gateway's log readers.
func (g *Gateway) Close() {
	g.End()
	gone := make(chan struct{})
	go func() { g.conns.Wait(); close(gone) }()
	select {
	case <-gone:
	case <-time.After(closeWait):
	}
	g.hubMu.Lock()
	defer g.hubMu.Unlock()
	for k, h := range g.hubs {
		h.stop()
		delete(g.hubs, k)
	}
}

// sendChanges sends the changes that take the client's view from before to
// pos. Only the last one carries pos: a client that loses its connection
// between them resumes from before and misses none.
func sendChanges(out sink, before, pos position, changes []Change) {
	for i, c := range changes {
		c.More = i < len(changes)-1
		if c.More {
			out.send("change", before, c)
		} else {
			out.send("change", pos, c)
		}
	}
}

// sink is where a listener's events go: an SSE stream, or one target on a
// WebSocket connection.
type sink interface {
	send(kind string, pos position, v any)
}

// open reads the listener's starting view. With a resume token the client
// already holds the view as of that sequence; if nothing on the listener's
// subjects has been written since, the client needs no snapshot.
//
// start is where the listener follows the log from.
func (g *Gateway) open(ctx context.Context, l *listener, token string) (s Snapshot, start position, fresh bool, err error) {
	if l.vector() {
		return g.openVector(ctx, l, token)
	}
	var resume uint64
	if token != "" {
		if resume, err = strconv.ParseUint(token, 10, 64); err != nil {
			return s, start, false, fmt.Errorf("%w: bad resume token %q", dataapi.ErrBadInput, token)
		}
	}
	s, fresh, err = g.openOne(ctx, l, resume)
	return s, position{n: s.ReadAt}, fresh, err
}

func (g *Gateway) openOne(ctx context.Context, l *listener, resume uint64) (s Snapshot, fresh bool, err error) {
	from, err := l.toLog(resume)
	if err != nil {
		return s, false, err
	}
	s, err = l.read(ctx, resume)
	if err != nil {
		return s, false, err
	}
	l.adopt(s)
	if resume == 0 {
		return s, true, nil
	}
	if s.ReadAt <= resume {
		return s, false, nil
	}
	stream, err := g.JS.Stream(ctx, l.stream())
	if err != nil {
		return s, false, err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return s, false, err
	}
	if info.State.FirstSeq > from+1 {
		return s, true, nil // the log no longer holds what the client missed
	}
	m, err := stream.GetMsg(ctx, from+1, jetstream.WithGetMsgSubject(l.filter))
	switch {
	case errors.Is(err, jetstream.ErrMsgNotFound):
		return s, false, nil
	case err != nil:
		return s, false, err
	}
	readAt, err := l.toLog(s.ReadAt)
	return s, m.Sequence <= readAt, err
}

// follow streams changes until the client goes away or, if maxDur > 0,
// the listener reaches its maximum duration. A principal on updates (a
// refreshed token, or a change to the user's roles) replaces the
// listener's and re-reads its view; an error there ends the listener.
func (g *Gateway) follow(ctx context.Context, out sink, l *listener, pos position, maxDur time.Duration, updates <-chan reauth, over <-chan struct{}) {
	log := g.logger()
	hb := g.Heartbeat
	if hb == 0 {
		hb = 15 * time.Second
	}
	cancel := func() {}
	if maxDur > 0 {
		ctx, cancel = context.WithTimeout(ctx, maxDur)
	}
	defer cancel()

	steps := make(chan step, 64)
	if err := g.feed(ctx, l, pos, steps); err != nil {
		out.send("error", pos, map[string]string{"error": err.Error()})
		return
	}

	tick := time.NewTicker(hb)
	defer tick.Stop()
	for {
		select {
		case <-over:
			// The client connects again, to another gateway, and resumes.
			out.send("expired", pos, map[string]any{"resumeAfter": pos.token()})
			return
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out.send("expired", pos, map[string]any{"resumeAfter": pos.token()})
			}
			return
		case <-tick.C:
			// A caller from another project listens only while a share
			// still admits it (ADR-0019, section 4).
			if err := l.sharedAccess(); err != nil {
				out.send("error", pos, map[string]any{"error": err.Error(), "status": dataapi.Status(err)})
				return
			}
			out.send("sync", pos, pos.sync())
		case done := <-l.rules:
			if err := l.reconsider(ctx, out, pos); err != nil {
				close(done)
				return
			}
			close(done)
		case u := <-updates:
			if u.err != nil {
				out.send("error", pos, map[string]any{"error": u.err.Error(), "status": dataapi.Status(u.err)})
				return
			}
			l.p = u.p
			changes, err := l.resync(ctx, pos.num())
			if err != nil {
				if ctx.Err() == nil {
					if errors.Is(err, dataapi.ErrDenied) {
						out.send("error", pos, map[string]any{"error": err.Error(), "status": dataapi.Status(err)})
						return
					}
					log.WarnContext(ctx, "realtime: resetting listener after token refresh", "err", err)
					out.send("reset", pos, map[string]any{"reason": err.Error()})
				}
				return
			}
			sendChanges(out, pos, pos, changes)
		case s := <-steps:
			before := pos
			pos = pos.advance(s.pos)
			if len(s.events) == 0 {
				if l.progressSync && len(steps) == 0 {
					out.send("sync", pos, pos.sync())
				}
				continue
			}
			changes, err := l.apply(ctx, s.events)
			if err != nil {
				if ctx.Err() != nil {
					continue
				}
				if errors.Is(err, dataapi.ErrDenied) {
					// The rules refuse this document listener: end it,
					// rather than asking the client to start over.
					out.send("error", pos, map[string]any{"error": err.Error(), "status": dataapi.Status(err)})
					return
				}
				// The view can no longer be kept: the client starts over.
				log.WarnContext(ctx, "realtime: resetting listener", "seq", s.pos, "err", err)
				out.send("reset", pos, map[string]any{"reason": err.Error()})
				return
			}
			if len(changes) == 0 && l.progressSync && len(steps) == 0 {
				// Writes to what it follows that leave its view as it was.
				out.send("sync", pos, pos.sync())
				continue
			}
			sendChanges(out, before, pos, changes)
		}
	}
}

func (g *Gateway) docSnapshot(ctx context.Context, l *listener, minVersion uint64) (Snapshot, error) {
	p, docPath := l.p, l.docPath
	// Read the applied sequence first: the document is at least that new,
	// so changes from there on can only repeat it, never skip one.
	readAt, err := l.applied(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	d, err := g.API.Get(ctx, p, docPath, minVersion)
	// Get waited until the projection had applied minVersion.
	readAt = max(readAt, minVersion)
	switch {
	case errors.Is(err, dataapi.ErrNotFound):
		if l.asksMissing() {
			// As in Firestore, the rules say who may know that nothing is there.
			_, ok, aerr := g.API.Allowed(ctx, p, "get", docPath, nil, nil)
			if aerr != nil {
				return Snapshot{}, aerr
			}
			if !ok {
				return Snapshot{}, dataapi.ErrDenied
			}
		}
		return Snapshot{Documents: []dataapi.Doc{}, ReadAt: readAt}, nil
	case l.asksMissing() && errors.Is(err, dataapi.ErrDenied):
		// In the words for a missing document: a reason, such as that no
		// match statement covers the path, would tell that it is there.
		return Snapshot{}, dataapi.ErrDenied
	case err != nil:
		return Snapshot{}, err
	}
	// The projection had applied at least d.Version when it served d, and the
	// listener follows only this document, so it can start right after it.
	return Snapshot{Documents: []dataapi.Doc{d}, ReadAt: max(readAt, d.Version)}, nil
}

// resumeToken is the client's resume token: a log position, or on a
// sharded database's query listener one sequence per shard (open parses it).
func resumeToken(r *http.Request) string {
	if tok := r.Header.Get("Last-Event-ID"); tok != "" {
		return tok
	}
	return r.URL.Query().Get("resumeAfter")
}

type sseWriter struct {
	w  http.ResponseWriter
	fl http.Flusher
}

func (s *sseWriter) send(kind string, pos position, v any) {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(s.w, "id: %s\nevent: %s\ndata: %s\n\n", pos.token(), kind, b)
	s.fl.Flush()
}

func (g *Gateway) logger() *slog.Logger {
	if g.Logger != nil {
		return g.Logger
	}
	return slog.Default()
}
