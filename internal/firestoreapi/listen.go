package firestoreapi

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

type rtChange struct {
	Type    string            `json:"type"`
	Path    string            `json:"path"`
	Data    map[string]any    `json:"data"`
	Types   map[string]string `json:"types"`
	Version uint64            `json:"version"`
	More    bool              `json:"more"`

	CreateTime *time.Time `json:"createTime"`
	UpdateTime *time.Time `json:"updateTime"`
}

type rtSnapshot struct {
	Documents []fbDoc `json:"documents"`
	ReadAt    uint64  `json:"readAt"`
}

// listenStream is one Firestore Listen stream: many targets, each a
// Flyerbase realtime listener (SSE), multiplexed onto one gRPC stream.
type listenStream struct {
	s   *server
	st  pb.Firestore_ListenServer
	tok string
	// server is set for a server SDK, which gets real times (see versionTime).
	server bool

	mu      sync.Mutex
	readAt  uint64
	targets map[int32]context.CancelFunc
	watches map[int32]watched // what each target asks for
	// at is how far each current target is consistent with the log.
	at map[int32]uint64
	// refused holds the limbo targets that ended with a refusal.
	refused map[int32]bool
	// accepted is set once a target was served with the stream's token.
	accepted bool
	over     chan error // why the stream ended
}

// end ends the stream with err, which the SDKs answer with a new one.
func (l *listenStream) end(err error) {
	select {
	case l.over <- err:
	default: // it has ended
	}
}

func (l *listenStream) accept() {
	l.mu.Lock()
	l.accepted = true
	l.mu.Unlock()
}

// tokenOver reports whether err says that a token which was good before is
// not any more. The stream has no newer one, but the SDK gets one for each
// stream that it opens, and resumes its targets there. To fail the target
// instead would end the app's listener for good.
func (l *listenStream) tokenOver(err error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted && status.Code(err) == codes.Unauthenticated
}

func (l *listenStream) send(r *pb.ListenResponse) error {
	if l.server {
		switch x := r.GetResponseType().(type) {
		case *pb.ListenResponse_TargetChange:
			if x.TargetChange.GetReadTime() != nil {
				x.TargetChange.ReadTime = readNow()
			}
		case *pb.ListenResponse_DocumentDelete:
			x.DocumentDelete.ReadTime = readNow()
		case *pb.ListenResponse_DocumentRemove:
			x.DocumentRemove.ReadTime = readNow()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.Send(r)
}

// consistent records that target id is consistent with the log at seq and,
// once every current target is at or past the stream's read time, tells
// the SDK that they are all consistent at the lowest of their positions:
// a snapshot across targets is then one point in the log. Read times only
// move forward on a stream, as the SDKs require; a target behind them
// (just added, at an older snapshot) holds them until it catches up, which
// its progress syncs make prompt.
func (l *listenStream) consistent(id int32, seq uint64) error {
	l.mu.Lock()
	if _, ok := l.targets[id]; !ok {
		l.mu.Unlock()
		return nil // removed while its event was on the way
	}
	l.at[id] = seq
	low := seq
	for _, p := range l.at {
		low = min(low, p)
	}
	if low < l.readAt {
		l.mu.Unlock()
		return nil
	}
	l.readAt = low
	rt := versionTime(low)
	l.mu.Unlock()
	return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: pb.TargetChange_NO_CHANGE, ReadTime: rt,
	}}})
}

// toDoc is server.toDoc with the times for this stream's SDK.
func (l *listenStream) toDoc(db string, d fbDoc) *pb.Document {
	out := l.s.toDoc(db, d)
	if !l.server {
		out.CreateTime, out.UpdateTime = versionTime(d.Version), versionTime(d.Version)
	}
	return out
}

func targetChange(kind pb.TargetChange_TargetChangeType, id int32) *pb.ListenResponse {
	return &pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: kind, TargetIds: []int32{id},
	}}}
}

func (s *server) Listen(st pb.Firestore_ListenServer) error {
	ctx := st.Context()
	l := &listenStream{s: s, st: st, tok: s.fb.token(ctx), server: isServerSDK(ctx), targets: map[int32]context.CancelFunc{}, watches: map[int32]watched{}, at: map[int32]uint64{}, over: make(chan error, 1)}
	defer func() {
		l.mu.Lock()
		for _, c := range l.targets {
			c()
		}
		l.mu.Unlock()
	}()
	go func() { l.end(l.receive(ctx)) }()
	return <-l.over
}

// receive adds and removes targets as the SDK asks, until the stream ends.
func (l *listenStream) receive(ctx context.Context) error {
	for {
		req, err := l.st.Recv()
		if err != nil {
			return err
		}
		db := req.GetDatabase()
		switch x := req.GetTargetChange().(type) {
		case *pb.ListenRequest_AddTarget:
			if err := l.add(ctx, db, x.AddTarget, req.GetLabels()[listenTags] == limboTag); err != nil {
				return err
			}
		case *pb.ListenRequest_RemoveTarget:
			l.mu.Lock()
			if c, ok := l.targets[x.RemoveTarget]; ok {
				c()
			}
			l.forget(x.RemoveTarget)
			refused := l.refused[x.RemoveTarget]
			delete(l.refused, x.RemoveTarget)
			l.mu.Unlock()
			if refused {
				continue
			}
			if err := l.send(targetChange(pb.TargetChange_REMOVE, x.RemoveTarget)); err != nil {
				return err
			}
		}
	}
}

func (l *listenStream) add(ctx context.Context, db string, t *pb.Target, limbo bool) error {
	id := t.GetTargetId()
	l.mu.Lock()
	delete(l.refused, id)
	l.mu.Unlock()
	names := t.GetDocuments().GetDocuments()
	if parent := t.GetQuery().GetParent(); parent != "" {
		names = []string{parent}
	}
	if err := l.s.check(db, names...); err != nil {
		return l.reject(id, err)
	}
	var doc string
	var q *fbQuery
	var p plan
	switch x := t.GetTargetType().(type) {
	case *pb.Target_Documents:
		if len(x.Documents.GetDocuments()) != 1 {
			return status.Error(codes.Unimplemented, "a document target must name exactly one document")
		}
		if doc = relPath(x.Documents.GetDocuments()[0]); doc == "" {
			return l.reject(id, status.Error(codes.InvalidArgument, "a document target must name a document"))
		}
	case *pb.Target_Query:
		var err error
		p, err = buildQuery(x.Query.GetParent(), x.Query.GetStructuredQuery())
		if err == nil && p.q.Nearest != nil {
			err = status.Error(codes.Unimplemented, "listening to a findNearest query is not supported, as in Firestore")
		}
		if err == nil && p.offset > 0 {
			err = status.Error(codes.Unimplemented, "listening to a query with an offset is not supported")
		}
		if err != nil {
			// The query is at fault, not the stream: ending the stream would
			// make the SDK reconnect and ask again, and fail the other targets.
			return l.reject(id, err)
		}
		qq := p.q
		qq.Limit = p.limit // 0: every match
		q = &qq
	default: // such as a pipeline, which this API version has no name for
		return l.reject(id, status.Error(codes.Unimplemented, "a target must be a document or a structured query"))
	}
	tctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	l.targets[id], l.watches[id] = cancel, watched{doc: doc, q: q, limbo: limbo}
	l.mu.Unlock()
	if err := l.send(targetChange(pb.TargetChange_ADD, id)); err != nil {
		return err
	}
	var end *endCut
	if p.end != nil {
		end = &endCut{end: p.end, orders: p.orders, q: p.q, in: map[string]bool{}}
	}
	go l.follow(tctx, db, id, doc, q, limbo, end, string(t.GetResumeToken()))
	return nil
}

// eventSeq is an event id as one log position: on a sharded database a
// query listener's ids hold one sequence per shard ("12.0.7.30"), and the
// position every shard has passed is min * shards (ADR-0013).
func eventSeq(id string) (uint64, bool) {
	parts := strings.Split(id, ".")
	var lo uint64
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return 0, false
		}
		if i == 0 || n < lo {
			lo = n
		}
	}
	return lo * uint64(len(parts)), true
}

// tokenFor tells the SDK the target's resume token: the realtime event id
// it has seen up to, which the gateway resumes from (Last-Event-ID).
func (l *listenStream) tokenFor(id int32, token string) error {
	return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: pb.TargetChange_NO_CHANGE, TargetIds: []int32{id}, ResumeToken: []byte(token),
	}}})
}

// follow relays one realtime listener's events as Firestore watch changes.
// Resume tokens are the gateway's event ids: a target added with one, and
// every reconnect after a dropped connection or an expired listener,
// resumes from it, so the gateway sends a snapshot only when the target
// missed changes it cannot replay. A token the gateway refuses (from
// another server, say) starts over with a snapshot, as Firestore does.
// Rounds that end soon after they began are spaced out, so that whatever
// ends them can't keep the SDK and the servers busy.
func (l *listenStream) follow(ctx context.Context, db string, id int32, doc string, q *fbQuery, limbo bool, end *endCut, token string) {
	reset := token != "" // the SDK holds documents: a snapshot replaces them
	if doc != "" {
		// The SDK keeps the token also when it has dropped the document, as
		// after errHidden. Resuming would then say that there is none.
		token = ""
	}
	all := q != nil && wholeQuery(*q)
	if all {
		// A token without the prefix is from when such a target held only
		// its first 1000 documents: the SDK may lack the others, and
		// resuming wouldn't send them.
		var ok bool
		if token, ok = strings.CutPrefix(token, allToken); !ok {
			token = ""
		}
	}
	sdkToken := func() string {
		if all {
			return allToken + token
		}
		return token
	}
	current := false
	var pause time.Duration
	for ctx.Err() == nil {
		seen, began := false, time.Now()
		err := l.s.fb.listen(ctx, l.tok, doc, q, token, func(ev sseEvent) error {
			if !seen {
				l.accept()
			}
			seen = true
			switch ev.Event {
			case "snapshot":
				var snap rtSnapshot
				if err := event.Unmarshal(ev.Data, &snap); err != nil {
					return err
				}
				if limbo && len(snap.Documents) == 1 {
					if err := l.resolveLimbo(ctx, snap.Documents[0]); err != nil {
						return err
					}
				}
				if reset {
					if err := l.send(targetChange(pb.TargetChange_RESET, id)); err != nil {
						return err
					}
				}
				reset, current, token = true, true, ev.ID
				end.clear()
				for _, d := range snap.Documents {
					pd := l.toDoc(db, d)
					if !end.keep(pd) {
						continue
					}
					if err := l.send(docChange(pd, id)); err != nil {
						return err
					}
				}
				if err := l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
					TargetChangeType: pb.TargetChange_CURRENT, TargetIds: []int32{id},
					ResumeToken: []byte(sdkToken()), ReadTime: versionTime(snap.ReadAt),
				}}}); err != nil {
					return err
				}
				return l.consistent(id, snap.ReadAt)
			case "change":
				var c rtChange
				if err := event.Unmarshal(ev.Data, &c); err != nil {
					return err
				}
				if err := l.sendChange(db, id, doc != "", end, c); err != nil {
					return err
				}
				if c.More {
					return nil
				}
				token = ev.ID
				seq, ok := eventSeq(ev.ID)
				if !ok {
					seq = c.Version
				}
				if current {
					if err := l.tokenFor(id, sdkToken()); err != nil {
						return err
					}
				}
				return l.consistent(id, seq)
			case "sync":
				seq, ok := eventSeq(ev.ID)
				if !ok || seq == 0 {
					return nil
				}
				token = ev.ID
				if !current {
					// Resumed with nothing to replay: the SDK's documents
					// are the target's view as of the token.
					current = true
					if err := l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
						TargetChangeType: pb.TargetChange_CURRENT, TargetIds: []int32{id},
						ResumeToken: []byte(sdkToken()), ReadTime: versionTime(seq),
					}}}); err != nil {
						return err
					}
				} else if err := l.tokenFor(id, sdkToken()); err != nil {
					return err
				}
				return l.consistent(id, seq)
			case "reset":
				token = ""
				return errReconnect
			case "expired":
				return errReconnect
			case "error":
				var e struct {
					Error  string `json:"error"`
					Status int    `json:"status"`
				}
				if err := event.Unmarshal(ev.Data, &e); err != nil {
					return err
				}
				if e.Status == 403 {
					msg := e.Error
					if msg == "" {
						msg = "permission denied"
					}
					return status.Error(codes.PermissionDenied, msg)
				}
			}
			return nil
		})
		if errors.Is(err, errReconnect) || err == nil {
			pause = nextPause(pause, time.Since(began))
			select {
			case <-time.After(pause):
			case <-ctx.Done():
			}
			continue
		}
		if !seen && token != "" && status.Code(err) == codes.InvalidArgument {
			token, reset = "", true
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if l.tokenOver(err) {
			l.end(err)
			return
		}
		l.mu.Lock()
		delete(l.at, id)
		delete(l.watches, id)
		if limbo || isLimboID(id, doc) {
			if l.refused == nil {
				l.refused = map[int32]bool{}
			}
			l.refused[id] = true
		}
		l.mu.Unlock()
		_ = l.reject(id, err)
		return
	}
}

// allToken starts the resume tokens of a query target that is served with
// documents=all.
const allToken = "all:"

// wholeQuery reports whether a listen needs documents=all: for every match,
// or for more than a page of them.
func wholeQuery(q fbQuery) bool { return q.Limit == 0 || q.Limit > query.MaxLimit }

// A listener that lasted settledRound opens again at once. After a shorter
// one, follow waits minPause, and twice as long after each further one, up
// to maxPause.
const (
	settledRound = time.Second
	minPause     = 50 * time.Millisecond
	maxPause     = 5 * time.Second
)

// nextPause is how long to wait after a round that lasted this long, when
// the wait before that round was last.
func nextPause(last, lasted time.Duration) time.Duration {
	if lasted >= settledRound {
		return 0
	}
	return min(max(2*last, minPause), maxPause)
}

// reject removes a target and tells the SDK why, which fails its listener.
func (l *listenStream) reject(id int32, err error) error {
	return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: pb.TargetChange_REMOVE, TargetIds: []int32{id}, Cause: status.Convert(err).Proto(),
	}}})
}

type reconnect struct{}

func (reconnect) Error() string { return "reconnect" }

var errReconnect error = reconnect{}

func docChange(d *pb.Document, id int32) *pb.ListenResponse {
	return &pb.ListenResponse{ResponseType: &pb.ListenResponse_DocumentChange{DocumentChange: &pb.DocumentChange{
		Document: d, TargetIds: []int32{id},
	}}}
}

// endCut keeps a query target's documents before its end cursor: the
// realtime listener follows the query without it, and the documents past
// the cursor are the end of its order, so with a limit too the first ones
// before the cursor are still all there. in is what the SDK holds.
type endCut struct {
	end    *pb.Cursor
	orders []*pb.StructuredQuery_Order
	q      fbQuery
	in     map[string]bool
}

// keep reports whether d belongs in the target, and records it.
func (e *endCut) keep(d *pb.Document) bool {
	if e == nil {
		return true
	}
	if pastEnd(d, e.end, e.orders, e.q) {
		return false
	}
	e.in[d.GetName()] = true
	return true
}

func (e *endCut) clear() {
	if e != nil {
		clear(e.in)
	}
}

func (l *listenStream) sendChange(db string, id int32, docTarget bool, end *endCut, c rtChange) error {
	name := db + "/documents/" + c.Path
	switch c.Type {
	case "added", "modified":
		d := l.toDoc(db, fbDoc{Path: c.Path, Data: c.Data, Types: c.Types, Version: c.Version, CreateTime: c.CreateTime, UpdateTime: c.UpdateTime})
		if !end.keep(d) {
			if !end.in[name] {
				return nil
			}
			// Moved past the end cursor: out of the target.
			delete(end.in, name)
			return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_DocumentRemove{DocumentRemove: &pb.DocumentRemove{
				Document: name, RemovedTargetIds: []int32{id}, ReadTime: versionTime(c.Version),
			}}})
		}
		return l.send(docChange(d, id))
	case "removed":
		if end != nil {
			if !end.in[name] {
				return nil
			}
			delete(end.in, name)
		}
		if docTarget {
			return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_DocumentDelete{DocumentDelete: &pb.DocumentDelete{
				Document: name, RemovedTargetIds: []int32{id}, ReadTime: versionTime(c.Version),
			}}})
		}
		return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_DocumentRemove{DocumentRemove: &pb.DocumentRemove{
			Document: name, RemovedTargetIds: []int32{id}, ReadTime: versionTime(c.Version),
		}}})
	}
	return nil
}
