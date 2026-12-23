package firestoreapi

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rtChange struct {
	Type    string            `json:"type"`
	Path    string            `json:"path"`
	Data    map[string]any    `json:"data"`
	Types   map[string]string `json:"types"`
	Version uint64            `json:"version"`
	More    bool              `json:"more"`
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

	mu      sync.Mutex
	readAt  uint64
	targets map[int32]context.CancelFunc
}

func (l *listenStream) send(r *pb.ListenResponse) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.Send(r)
}

// consistent tells the SDK that every current target is consistent at seq.
// Read times only move forward on a stream, as the SDKs require.
func (l *listenStream) consistent(seq uint64) error {
	l.mu.Lock()
	if seq > l.readAt {
		l.readAt = seq
	}
	rt := versionTime(l.readAt)
	l.mu.Unlock()
	return l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: pb.TargetChange_NO_CHANGE, ReadTime: rt,
	}}})
}

func targetChange(kind pb.TargetChange_TargetChangeType, id int32) *pb.ListenResponse {
	return &pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
		TargetChangeType: kind, TargetIds: []int32{id},
	}}}
}

func (s *server) Listen(st pb.Firestore_ListenServer) error {
	ctx := st.Context()
	l := &listenStream{s: s, st: st, tok: s.fb.token(ctx), targets: map[int32]context.CancelFunc{}}
	defer func() {
		l.mu.Lock()
		for _, c := range l.targets {
			c()
		}
		l.mu.Unlock()
	}()
	for {
		req, err := st.Recv()
		if err != nil {
			return err
		}
		db := req.GetDatabase()
		switch x := req.GetTargetChange().(type) {
		case *pb.ListenRequest_AddTarget:
			if err := l.add(ctx, db, x.AddTarget); err != nil {
				return err
			}
		case *pb.ListenRequest_RemoveTarget:
			l.mu.Lock()
			if c, ok := l.targets[x.RemoveTarget]; ok {
				c()
				delete(l.targets, x.RemoveTarget)
			}
			l.mu.Unlock()
			if err := l.send(targetChange(pb.TargetChange_REMOVE, x.RemoveTarget)); err != nil {
				return err
			}
		}
	}
}

func (l *listenStream) add(ctx context.Context, db string, t *pb.Target) error {
	id := t.GetTargetId()
	var doc string
	var q *fbQuery
	var p plan
	switch x := t.GetTargetType().(type) {
	case *pb.Target_Documents:
		if len(x.Documents.GetDocuments()) != 1 {
			return status.Error(codes.Unimplemented, "a document target must name exactly one document")
		}
		doc = relPath(x.Documents.GetDocuments()[0])
	case *pb.Target_Query:
		var err error
		p, err = buildQuery(x.Query.GetParent(), x.Query.GetStructuredQuery())
		if err != nil {
			return err
		}
		if p.offset > 0 || p.end != nil {
			return status.Error(codes.Unimplemented, "listening to a query with an offset or end cursor is not supported")
		}
		qq := p.q
		if p.limit > 0 {
			qq.Limit = p.limit
		} else {
			qq.Limit = 1000
		}
		q = &qq
	}
	tctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	l.targets[id] = cancel
	l.mu.Unlock()
	if err := l.send(targetChange(pb.TargetChange_ADD, id)); err != nil {
		return err
	}
	resumed := len(t.GetResumeToken()) > 0
	go l.follow(tctx, db, id, doc, q, resumed)
	return nil
}

// follow relays one realtime listener's events as Firestore watch changes,
// reconnecting with a fresh snapshot when the gateway resets or expires it.
func (l *listenStream) follow(ctx context.Context, db string, id int32, doc string, q *fbQuery, reset bool) {
	for ctx.Err() == nil {
		err := l.s.fb.listen(ctx, l.tok, doc, q, func(ev sseEvent) error {
			switch ev.Event {
			case "snapshot":
				var snap rtSnapshot
				if err := json.Unmarshal(ev.Data, &snap); err != nil {
					return err
				}
				if reset {
					if err := l.send(targetChange(pb.TargetChange_RESET, id)); err != nil {
						return err
					}
				}
				reset = true
				for _, d := range snap.Documents {
					if err := l.send(docChange(l.s.toDoc(db, d), id)); err != nil {
						return err
					}
				}
				if err := l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
					TargetChangeType: pb.TargetChange_CURRENT, TargetIds: []int32{id},
					ResumeToken: []byte(ev.ID), ReadTime: versionTime(snap.ReadAt),
				}}}); err != nil {
					return err
				}
				return l.consistent(snap.ReadAt)
			case "change":
				var c rtChange
				if err := json.Unmarshal(ev.Data, &c); err != nil {
					return err
				}
				if err := l.sendChange(db, id, doc != "", c); err != nil {
					return err
				}
				if c.More {
					return nil
				}
				seq, err := strconv.ParseUint(ev.ID, 10, 64)
				if err != nil {
					seq = c.Version
				}
				return l.consistent(seq)
			case "reset", "expired":
				return errReconnect
			}
			return nil
		})
		if errors.Is(err, errReconnect) || err == nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		_ = l.send(&pb.ListenResponse{ResponseType: &pb.ListenResponse_TargetChange{TargetChange: &pb.TargetChange{
			TargetChangeType: pb.TargetChange_REMOVE, TargetIds: []int32{id}, Cause: status.Convert(err).Proto(),
		}}})
		return
	}
}

type reconnect struct{}

func (reconnect) Error() string { return "reconnect" }

var errReconnect error = reconnect{}

func docChange(d *pb.Document, id int32) *pb.ListenResponse {
	return &pb.ListenResponse{ResponseType: &pb.ListenResponse_DocumentChange{DocumentChange: &pb.DocumentChange{
		Document: d, TargetIds: []int32{id},
	}}}
}

func (l *listenStream) sendChange(db string, id int32, docTarget bool, c rtChange) error {
	name := db + "/documents/" + c.Path
	switch c.Type {
	case "added", "modified":
		return l.send(docChange(l.s.toDoc(db, fbDoc{Path: c.Path, Data: c.Data, Types: c.Types, Version: c.Version}), id))
	case "removed":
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
