package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// listener is one listener's state: the documents in its view, in query
// order. The gateway keeps it so that it can hold a query's limit window
// (sending removals when documents fall out and refilling from the
// projection) and re-authorize the view when the rules or the caller's
// token change, by diffing against a fresh read.
type listener struct {
	g *Gateway
	p dataapi.Principal

	docPath string      // a document listener, or
	q       query.Query // a query listener (normalized, so Limit > 0)
	filter  string      // the log subjects it follows
	// sh is the shard a document listener reads on a sharded database
	// (N > 1); zero otherwise. Positions are then that shard's API
	// versions, seq * N + K (ADR-0013).
	sh subject.Shard
	// progressSync sends a sync whenever the log has moved past the
	// listener with nothing for it (once the events queued so far are
	// handled), not only on the heartbeat (GET /v1/listen?sync=progress).
	progressSync bool

	window []item
	// more is true when documents beyond the window may match.
	more bool
	// floor: events at or below this sequence are already reflected in
	// the window, because it was read from the projection at that point.
	floor uint64
	// shards and floors are set for a query listener on a sharded
	// database: floor per shard, as stream sequences (ADR-0013).
	shards   int
	floors   []uint64
	revision string
}

type item struct {
	dataapi.Doc
	eventID, txID string
}

func newListener(g *Gateway, p dataapi.Principal, docPath, rawQuery string) (*listener, error) {
	l, err := parseListener(g, p, docPath, rawQuery)
	if err != nil {
		return nil, err
	}
	if err := l.sharedAccess(); err != nil {
		return nil, err
	}
	return l, nil
}

func parseListener(g *Gateway, p dataapi.Principal, docPath, rawQuery string) (*listener, error) {
	l := &listener{g: g, p: p}
	var err error
	switch {
	case docPath != "" && rawQuery == "":
		l.docPath = strings.Trim(docPath, "/")
		if n := len(strings.Split(l.docPath, "/")); n%2 != 0 {
			return nil, fmt.Errorf("%w: %q is not a document path", dataapi.ErrBadInput, l.docPath)
		}
		if n := g.shards(); n > 1 {
			if l.sh, err = g.Scope.ShardFor(l.docPath, n); err == nil {
				l.filter, err = l.sh.Document(l.docPath)
			}
		} else {
			l.filter, err = g.Scope.Document(l.docPath)
		}
	case rawQuery != "" && docPath == "":
		var q query.Query
		dec := json.NewDecoder(strings.NewReader(rawQuery))
		dec.DisallowUnknownFields()
		if err = event.Decode(dec, &q); err != nil {
			return nil, fmt.Errorf("%w: query: %w", dataapi.ErrBadInput, err)
		}
		if l.q, err = q.Normalize(); err != nil {
			return nil, err
		}
		if l.q.IsGroup() {
			// Subjects cannot match a segment at any depth: follow every
			// document and keep the group's (inView checks the path).
			l.filter, err = g.Scope.DocumentPattern("{path=**}")
		} else {
			l.filter, err = g.Scope.DocumentPattern(l.q.Collection + "/{id}")
		}
		if n := g.shards(); n > 1 {
			l.shards, l.floors = n, make([]uint64, n)
		}
	default:
		return nil, fmt.Errorf("%w: give either doc or query", dataapi.ErrBadInput)
	}
	if errors.Is(err, subject.ErrInvalid) {
		err = fmt.Errorf("%w: %w", dataapi.ErrBadInput, err)
	}
	return l, err
}

// read reads the listener's view from the projection, at least as new as
// minVersion.
func (l *listener) read(ctx context.Context, minVersion uint64) (Snapshot, error) {
	if l.docPath != "" {
		return l.g.docSnapshot(ctx, l, minVersion)
	}
	var positions []uint64
	if l.vector() {
		// Each shard's applied sequence before the query: a floor for it.
		var err error
		if positions, err = l.g.shardsApplied(ctx); err != nil {
			return Snapshot{}, err
		}
	}
	res, err := l.g.API.Query(ctx, l.p, dataapi.QueryRequest{Query: l.q, MinVersion: minVersion})
	s := Snapshot{Documents: res.Documents, ReadAt: res.ReadAt, NextCursor: res.NextCursor}
	if positions != nil {
		s.Positions = positions
		s.ReadAt = position{vec: positions}.num()
	}
	return s, err
}

// adopt makes a snapshot the listener's state.
func (l *listener) adopt(s Snapshot) {
	l.window = l.window[:0]
	for _, d := range s.Documents {
		l.window = append(l.window, item{Doc: d})
	}
	l.more = s.NextCursor != ""
	l.floor = max(l.floor, s.ReadAt)
	for k, p := range s.Positions {
		l.floors[k] = max(l.floors[k], p)
	}
}

// reflected reports whether the view already holds the event at position
// seq, because it was read from the projection at or after it.
func (l *listener) reflected(seq uint64) bool {
	if l.vector() {
		n := uint64(l.shards)
		return seq/n <= l.floors[seq%n]
	}
	return seq <= l.floor
}

// resync reads the view afresh at or after pos and returns how it differs
// from what the client holds.
func (l *listener) resync(ctx context.Context, pos uint64) ([]Change, error) {
	old := l.snapshotOfWindow()
	s, err := l.read(ctx, pos)
	if err != nil {
		return nil, err
	}
	l.adopt(s)
	return l.diff(old, max(pos, s.ReadAt)), nil
}

func (l *listener) snapshotOfWindow() map[string]item {
	m := make(map[string]item, len(l.window))
	for _, it := range l.window {
		m[it.Path] = it
	}
	return m
}

// diff lists what changed between an earlier window and the current one:
// removals first, then additions and modifications in window order.
func (l *listener) diff(old map[string]item, seq uint64) []Change {
	var out []Change
	cur := l.snapshotOfWindow()
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for p := range old {
			if !yield(p) {
				return
			}
		}
	}) {
		if _, ok := cur[p]; !ok {
			out = append(out, Change{Type: Removed, Path: p, Version: seq, NewIndex: -1})
		}
	}
	for i, it := range l.window {
		was, ok := old[it.Path]
		switch {
		case !ok:
			out = append(out, Change{Type: Added, Path: it.Path, Data: it.Data, Types: it.Types, Version: it.Version, CreateTime: it.CreateTime, UpdateTime: it.UpdateTime, EventID: it.eventID, TransactionID: it.txID, NewIndex: i})
		case was.Version != it.Version:
			out = append(out, Change{Type: Modified, Path: it.Path, Data: it.Data, Types: it.Types, Version: it.Version, CreateTime: it.CreateTime, UpdateTime: it.UpdateTime, EventID: it.eventID, TransactionID: it.txID, NewIndex: i})
		}
	}
	return out
}

// apply folds the events of one step into the view and returns the changes
// the client should see: how the view differs after all of them.
func (l *listener) apply(ctx context.Context, ms []logMsg) ([]Change, error) {
	if len(ms) == 1 {
		return l.applyEvent(ctx, ms[0])
	}
	old := l.snapshotOfWindow()
	byPath := map[string]Change{} // the last change an event made to its document
	for _, m := range ms {
		changes, err := l.applyEvent(ctx, m)
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			if c.EventID != "" {
				byPath[c.Path] = c
			}
		}
	}
	changes := l.diff(old, ms[len(ms)-1].seq)
	for i := range changes {
		c := &changes[i]
		if by, ok := byPath[c.Path]; ok && by.Type == Removed == (c.Type == Removed) {
			c.Version, c.EventID, c.TransactionID = by.Version, by.EventID, by.TransactionID
		}
	}
	return changes, nil
}

// applyEvent folds one log event into the view and returns the changes it
// makes.
func (l *listener) applyEvent(ctx context.Context, m logMsg) ([]Change, error) {
	seq := m.seq
	if l.reflected(seq) {
		return nil, nil
	}
	_, path, err := subject.ParseDocument(m.subject)
	if err != nil {
		return nil, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.data, &ev); err != nil {
		return nil, err
	}
	dd, err := ev.Document()
	if err != nil {
		return nil, err
	}
	data, types := dd.New, dd.Types
	idx := slices.IndexFunc(l.window, func(it item) bool { return it.Path == path })
	if idx >= 0 && l.window[idx].Version >= seq {
		return nil, nil // a refill already read a newer version
	}

	in, changedRules, err := l.inView(ctx, path, data, types)
	if err != nil {
		return nil, err
	}
	if changedRules {
		// What is in view may have changed for documents that did not:
		// read the view again under the new rules.
		return l.resync(ctx, seq)
	}
	if !in && idx < 0 {
		return nil, nil
	}
	old := l.snapshotOfWindow()
	if idx >= 0 {
		l.window = slices.Delete(l.window, idx, idx+1)
	}
	if in {
		ut := ev.Time
		var ct *time.Time
		switch {
		case ev.Type == event.DocumentCreated:
			ct = &ut
		case idx >= 0:
			ct = old[path].CreateTime
		}
		l.window = append(l.window, item{Doc: dataapi.Doc{Path: path, Data: data, Types: types, Version: seq, CreateTime: ct, UpdateTime: &ut}, eventID: ev.ID, txID: ev.TransactionID})
	}
	if l.docPath == "" {
		ok, err := l.fit(ctx, path, seq)
		if err != nil {
			return nil, err
		}
		if !ok {
			// An order value is an array or object: let the database order it.
			return l.resync(ctx, seq)
		}
	}
	changes := l.diff(old, seq)
	for i := range changes {
		if changes[i].Path == path {
			changes[i].EventID, changes[i].TransactionID = ev.ID, ev.TransactionID
		}
	}
	return changes, nil
}

// inView decides whether a version of a document belongs in the view, and
// reports whether the rules' revision changed since the last decision.
func (l *listener) inView(ctx context.Context, path string, data map[string]any, types map[string]string) (in, changedRules bool, err error) {
	action, rctx := "get", map[string]any(nil)
	if l.docPath != "" {
		if path != l.docPath || data == nil {
			return false, false, nil
		}
	} else {
		if !l.q.Scope(path) || !query.Match(l.q, query.Document{Path: path, Data: data, Types: types}) {
			return false, false, nil
		}
		action, rctx = "list", map[string]any{"limit": l.q.Limit}
	}
	rev, ok, err := l.g.API.Allowed(ctx, l.p, action, path, data, rctx)
	if err != nil {
		return false, false, err
	}
	if rev != "" {
		changedRules = l.revision != "" && rev != l.revision
		l.revision = rev
	}
	return ok, changedRules, nil
}

// fit sorts the window and holds it to the query's limit. A document that
// lands past the end of a full window is dropped; one that lands last
// while more documents may follow is dropped too, since an unseen
// document could sort before it. When the window has room and more
// documents may match, it is refilled from the projection. ok is false if
// the order cannot be decided in memory.
func (l *listener) fit(ctx context.Context, path string, seq uint64) (ok bool, err error) {
	if !l.sort() {
		return false, nil
	}
	if len(l.window) > l.q.Limit {
		l.window = l.window[:l.q.Limit]
		l.more = true
	}
	if n := len(l.window); l.more && n > 0 && l.window[n-1].Path == path {
		l.window = l.window[:n-1]
	}
	if l.more && len(l.window) < l.q.Limit {
		return l.refill(ctx, seq)
	}
	return true, nil
}

func queryDoc(d dataapi.Doc) query.Document {
	return query.Document{Path: d.Path, Data: d.Data, Types: d.Types}
}

func (l *listener) sort() bool {
	ok := true
	slices.SortStableFunc(l.window, func(a, b item) int {
		c, known := query.Compare(l.q, queryDoc(a.Doc), queryDoc(b.Doc))
		ok = ok && known
		return c
	})
	return ok
}

// refill reads the documents after the window's last one, at or after
// seq, to bring the window back to its limit.
func (l *listener) refill(ctx context.Context, seq uint64) (bool, error) {
	q := l.q
	q.Limit = l.q.Limit - len(l.window)
	if n := len(l.window); n > 0 {
		last := l.window[n-1]
		c := query.Cursor{Path: last.Path}
		for _, o := range l.q.FieldOrders() {
			v, _ := query.Lookup(last.Data, o.Field)
			raw, err := json.Marshal(v)
			if err != nil {
				return false, err
			}
			c.Add(o.Field, raw, last.Types)
		}
		q.StartAt, q.StartAfter = "", c.Encode()
	}
	res, err := l.g.API.Query(ctx, l.p, dataapi.QueryRequest{Query: q, MinVersion: seq})
	if err != nil {
		return false, err
	}
	for _, d := range res.Documents {
		if i := slices.IndexFunc(l.window, func(it item) bool { return it.Path == d.Path }); i >= 0 {
			if l.window[i].Version >= d.Version {
				continue
			}
			l.window = slices.Delete(l.window, i, i+1)
		}
		l.window = append(l.window, item{Doc: d})
	}
	l.more = res.NextCursor != ""
	if !l.sort() {
		return false, nil
	}
	if len(l.window) > l.q.Limit {
		l.window = l.window[:l.q.Limit]
		l.more = true
	}
	return true, nil
}

// sharedAccess is nil unless the listener's caller is from another project
// and no share admits it on the listener's target any more.
func (l *listener) sharedAccess() error {
	if l.p.Shared == nil {
		return nil
	}
	return l.g.API.SharedAccess(l.p, l.docPath, l.q.Collection, l.q.CollectionGroup)
}
