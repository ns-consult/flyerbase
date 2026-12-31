package firestoreapi

import (
	"context"
	"encoding/json"
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// The SDKs label a document target that they add by themselves, because a
// query's result lacks a document that they hold and that fits the query: it
// is in limbo.
const (
	listenTags = "goog-listen-tags"
	limboTag   = "limbo-document"
)

// isLimboID reports whether an SDK that doesn't label its limbo targets means
// one: they have odd ids, and those of the app's listeners are even.
//
// When a limbo target is refused, the SDKs send its removal all the same. Like
// Firestore, the server doesn't answer that: the target has ended already, and
// the SDKs count the answers. Any other target that was refused is removed only
// by an SDK that hasn't seen the refusal yet. It waits for the answer before it
// listens under that id again.
func isLimboID(id int32, doc string) bool {
	return doc != "" && id%2 == 1
}

// watched is what a target asks for.
type watched struct {
	doc   string   // the path of a document target
	q     *fbQuery // or the query of a query target
	limbo bool
}

var errHidden = status.Error(codes.PermissionDenied, "a query that this client listens to finds this document, and the rules don't let the client list it")

// resolveLimbo decides on the document d of a limbo target. Firestore's rules
// refuse a query that could find a document which the caller may not list. Here
// such a query finds the others, so the SDK may hold a document that fits the
// query and that the query never brings. If it then may get the document, it
// takes the query's result for incomplete for ever. So the target is refused,
// as if the caller could not get the document either: the SDK drops it, and the
// query is complete with what the rules let it list.
//
// To drop it would be wrong if the client shows the document anywhere else, in a
// listener of its own or in another query. Then the queries that lack it are
// refused instead, as on Firestore.
func (l *listenStream) resolveLimbo(ctx context.Context, d fbDoc) error {
	l.mu.Lock()
	shown := false
	fits := map[int32]*fbQuery{}
	for id, w := range l.watches {
		switch {
		case w.q != nil:
			if w.q.finds(d) {
				fits[id] = w.q
			}
		case w.doc == d.Path && !w.limbo:
			shown = true
		}
	}
	l.mu.Unlock()
	var lack []int32
	for id, q := range fits {
		listed, err := l.lists(ctx, *q, d.Path)
		if err != nil {
			slog.WarnContext(ctx, "firestore: ask whether a query lists a document", "err", err)
			return nil // the SDK gets the document, and goes on waiting
		}
		if listed {
			shown = true
		} else {
			lack = append(lack, id)
		}
	}
	if len(lack) == 0 {
		return nil
	}
	if !shown {
		return errHidden
	}
	for _, id := range lack {
		l.mu.Lock()
		if c, ok := l.targets[id]; ok {
			c()
			l.forget(id)
		} else {
			id = 0 // removed meanwhile
		}
		l.mu.Unlock()
		if id == 0 {
			continue
		}
		if err := l.reject(id, status.Error(codes.PermissionDenied, "the rules don't let the caller list every document that this query finds")); err != nil {
			return err
		}
	}
	return nil
}

// forget removes a target. The caller holds l.mu.
func (l *listenStream) forget(id int32) {
	delete(l.targets, id)
	delete(l.at, id)
	delete(l.watches, id)
}

// finds reports whether d fits q, whoever asks. Cursors and the limit don't count.
func (q fbQuery) finds(d fbDoc) bool {
	raw, err := json.Marshal(q)
	if err != nil {
		return false
	}
	var qq query.Query
	if err := event.Unmarshal(raw, &qq); err != nil {
		return false
	}
	qq.StartAt, qq.StartAfter, qq.Limit = "", "", 0
	if qq, err = qq.Normalize(); err != nil {
		return false
	}
	return qq.Scope(d.Path) && query.Match(qq, query.Document{Path: d.Path, Data: d.Data, Types: d.Types})
}

// lists asks the Data API whether the rules let the caller find the document at
// path with q.
func (l *listenStream) lists(ctx context.Context, q fbQuery, path string) (bool, error) {
	q.Whole = &fbWhole{Limit: q.Limit}
	q.Limit, q.OrderBy, q.StartAt, q.StartAfter, q.Consistency = 1, nil, "", "", "strong"
	q.Where = append(q.Where[:len(q.Where):len(q.Where)], fbFilter{Field: nameField, Op: "==", Value: path})
	r, err := l.s.fb.query(ctx, q)
	return len(r.Documents) > 0, err
}
