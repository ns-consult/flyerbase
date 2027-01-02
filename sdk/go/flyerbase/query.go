package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"sort"
	"time"
)

// Filter is one condition of a query: a field filter made with Where, or
// a composite made with Or and And.
type Filter struct {
	Field string   `json:"field,omitempty"`
	Op    string   `json:"op,omitempty"`
	Value any      `json:"value,omitempty"`
	Or    []Filter `json:"or,omitempty"`
	And   []Filter `json:"and,omitempty"`
}

// Where is a field filter. op is one of ==, !=, <, <=, >, >=, in,
// not-in, array-contains and array-contains-any; the field __name__
// filters on the document id.
func Where(field, op string, value any) Filter { return Filter{Field: field, Op: op, Value: value} }

// MarshalJSON writes the filter as the Data API takes it: a time in its value, for
// one, as documents hold it.
func (f Filter) MarshalJSON() ([]byte, error) {
	type plain Filter
	w := struct {
		plain
		Types map[string]string `json:"types,omitempty"`
	}{plain: plain(f)}
	w.Value, w.Types = encodeValue(f.Value, typeDouble)
	return json.Marshal(w)
}

// Or matches when any of the filters matches.
func Or(f ...Filter) Filter { return Filter{Or: f} }

// And matches when every filter matches.
func And(f ...Filter) Filter { return Filter{And: f} }

type order struct {
	Field     string `json:"field"`
	Direction string `json:"direction,omitempty"`
}

// Query is a structured query over one collection or a collection group.
// Its methods return a changed copy, so a Query can be reused.
type Query struct {
	c   *Client
	req queryRequest
}

type queryRequest struct {
	Collection      string   `json:"collection,omitempty"`
	CollectionGroup string   `json:"collectionGroup,omitempty"`
	Where           []Filter `json:"where,omitempty"`
	OrderBy         []order  `json:"orderBy,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	StartAt         string   `json:"startAt,omitempty"`
	StartAfter      string   `json:"startAfter,omitempty"`
	MinVersion      int64    `json:"minVersion,omitempty"`
	MinPositions    []int64  `json:"minPositions,omitempty"`
	Consistency     string   `json:"consistency,omitempty"`
}

// Collection is a query over the collection at path, such as posts or
// posts/p1/comments.
func (c *Client) Collection(path string) Query {
	return Query{c: c, req: queryRequest{Collection: path}}
}

// CollectionGroup is a query over every collection whose last segment is
// id, at any depth.
func (c *Client) CollectionGroup(id string) Query {
	return Query{c: c, req: queryRequest{CollectionGroup: id}}
}

// Doc is the document with this id in the query's collection.
func (q Query) Doc(id string) DocumentRef { return q.c.Doc(q.req.Collection + "/" + id) }

func (q Query) clone() Query {
	q.req.Where = append([]Filter(nil), q.req.Where...)
	q.req.OrderBy = append([]order(nil), q.req.OrderBy...)
	return q
}

// Where adds filters; every one must match.
func (q Query) Where(f ...Filter) Query {
	q = q.clone()
	q.req.Where = append(q.req.Where, f...)
	return q
}

// OrderBy adds an ordering: field ascending, or descending if desc.
func (q Query) OrderBy(field string, desc bool) Query {
	q = q.clone()
	o := order{Field: field}
	if desc {
		o.Direction = "desc"
	}
	q.req.OrderBy = append(q.req.OrderBy, o)
	return q
}

// Limit sets the page size (default 100, at most 1000).
func (q Query) Limit(n int) Query { q.req.Limit = n; return q }

// StartAfter continues after a page's NextCursor.
func (q Query) StartAfter(cursor string) Query {
	q.req.StartAt, q.req.StartAfter = "", cursor
	return q
}

// StartAt continues at a page's NextCursor, including that document.
func (q Query) StartAt(cursor string) Query { q.req.StartAt, q.req.StartAfter = cursor, ""; return q }

// MinVersion waits until the server's view has caught up with version v.
func (q Query) MinVersion(v int64) Query { q.req.MinVersion = v; return q }

// MinPositions waits until the server's view has caught up with the Positions
// of an earlier Page or Aggregates, on a database with several shards.
func (q Query) MinPositions(p []int64) Query { q.req.MinPositions = p; return q }

// Strong makes the query, and an Aggregate or Listen of it, start from every
// write that was committed before it, by whoever and through any server.
func (q Query) Strong() Query { q.req.Consistency = consistencyStrong; return q }

// Page is one page of query results.
type Page struct {
	Documents []*Snapshot `json:"documents"`
	// ReadAt is the log sequence the page is consistent with.
	ReadAt int64 `json:"readAt"`
	// Positions are, on a database with several shards, the sequence of each
	// shard's log that the page is consistent with; else there are none.
	// ReadAt is then no version to wait for: use MinPositions.
	Positions []int64 `json:"positions"`
	// NextCursor is set when there may be more: pass it to StartAfter.
	NextCursor string `json:"nextCursor"`
	// OmittedRules are permit rules the server could not turn into a
	// filter; documents only they allow are missing.
	OmittedRules []string `json:"omittedRules"`
}

// Get runs the query and returns one page.
func (q Query) Get(ctx context.Context) (*Page, error) {
	type page Page
	var p struct {
		page
		Documents []wireDoc `json:"documents"`
	}
	if err := q.c.do(ctx, http.MethodPost, "/v1/query", q.req, nil, &p); err != nil {
		return nil, err
	}
	out := Page(p.page)
	out.Documents = make([]*Snapshot, len(p.Documents))
	for i, d := range p.Documents {
		s, err := q.c.snapshot(d, true)
		if err != nil {
			return nil, err
		}
		out.Documents[i] = s
	}
	return &out, nil
}

// All runs the query page by page and returns every document. Pages after
// the first read at least what the page before them did.
func (q Query) All(ctx context.Context) ([]*Snapshot, error) {
	var out []*Snapshot
	for {
		p, err := q.Get(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Documents...)
		if p.NextCursor == "" {
			return out, nil
		}
		q = q.StartAfter(p.NextCursor)
		q.req.Consistency = "" // what the first page waited for is there
		if len(p.Positions) > 0 {
			q.req.MinPositions = p.Positions
		} else if q.req.MinVersion < p.ReadAt {
			q.req.MinVersion = p.ReadAt
		}
	}
}

// Transform changes a field from its value at commit.
type Transform struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value,omitempty"`
}

// MarshalJSON writes the transform as the Data API takes it, with the types of its
// values.
func (t Transform) MarshalJSON() ([]byte, error) {
	type plain Transform
	w := struct {
		plain
		Types map[string]string `json:"types,omitempty"`
	}{plain: plain(t)}
	w.Value, w.Types = encodeValue(t.Value, "")
	return json.Marshal(w)
}

// ServerTimestamp sets field to the commit time.
func ServerTimestamp(field string) Transform { return Transform{Field: field, Op: "serverTimestamp"} }

// Increment adds n to field (a missing field counts as 0).
func Increment(field string, n float64) Transform {
	return Transform{Field: field, Op: "increment", Value: n}
}

// ArrayUnion adds the values to the array at field that it lacks.
func ArrayUnion(field string, v ...any) Transform {
	return Transform{Field: field, Op: "arrayUnion", Value: v}
}

// ArrayRemove removes every copy of the values from the array at field.
func ArrayRemove(field string, v ...any) Transform {
	return Transform{Field: field, Op: "arrayRemove", Value: v}
}

type write struct {
	Op         string            `json:"op"`
	Path       string            `json:"path"`
	Data       Data              `json:"data,omitempty"`
	Types      map[string]string `json:"types,omitempty"`
	UpdateMask []string          `json:"updateMask,omitempty"`
	IfVersion  *int64            `json:"ifVersion,omitempty"`
	Transforms []Transform       `json:"transforms,omitempty"`
}

// CommitResult is a committed batch or transaction: one WriteResult per
// write, in order.
type CommitResult struct {
	TransactionID string         `json:"transactionId"`
	Writes        []*WriteResult `json:"writes"`
}

// Batch is up to 500 writes that commit together or not at all.
type Batch struct {
	c      *Client
	writes []write
}

// Batch starts an empty batch.
func (c *Client) Batch() *Batch { return &Batch{c: c} }

// BatchOption changes one write of a batch or transaction.
type BatchOption func(*write)

// At makes the write fail the whole commit with ErrConflict unless the
// document is at version v (0: it must not exist).
func At(v int64) BatchOption { return func(w *write) { w.IfVersion = &v } }

// With adds transforms, applied after the write's data.
func With(t ...Transform) BatchOption {
	return func(w *write) { w.Transforms = append(w.Transforms, t...) }
}

func (b *Batch) add(op string, d DocumentRef, data Data, mask []string, opts []BatchOption) *Batch {
	data, types := encodeData(data, mask != nil)
	w := write{Op: op, Path: d.Path, Data: data, Types: types, UpdateMask: mask}
	for _, o := range opts {
		o(&w)
	}
	b.writes = append(b.writes, w)
	return b
}

// Create creates the document; the commit fails if it exists.
func (b *Batch) Create(d DocumentRef, data Data, opts ...BatchOption) *Batch {
	return b.add("create", d, data, nil, opts)
}

// Set writes the whole document, creating it if needed.
func (b *Batch) Set(d DocumentRef, data Data, opts ...BatchOption) *Batch {
	return b.add("set", d, data, nil, opts)
}

// Update changes the given fields (dotted paths allowed); the document
// must exist.
func (b *Batch) Update(d DocumentRef, fields Data, opts ...BatchOption) *Batch {
	return b.add("update", d, fields, maskOf(fields), opts)
}

// Merge writes the given fields, creating the document if needed.
func (b *Batch) Merge(d DocumentRef, fields Data, opts ...BatchOption) *Batch {
	return b.add("merge", d, fields, maskOf(fields), opts)
}

// Delete deletes the document.
func (b *Batch) Delete(d DocumentRef, opts ...BatchOption) *Batch {
	return b.add("delete", d, nil, nil, opts)
}

// Len is the number of writes so far.
func (b *Batch) Len() int { return len(b.writes) }

// Commit sends every write. An empty batch commits nothing.
func (b *Batch) Commit(ctx context.Context) (*CommitResult, error) {
	if len(b.writes) == 0 {
		return &CommitResult{}, nil
	}
	var r CommitResult
	if err := b.c.doWrite(ctx, http.MethodPost, "/v1/batch", map[string]any{"writes": b.writes}, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Tx is one attempt of a transaction: read every document first, then
// add writes. The writes commit only if no document read has changed.
type Tx struct {
	Batch
	reads  map[string]int64
	floors map[string]int64
	// checked is an error RunTransaction retries when fn returns it: the
	// conflict of a Check, or a read that the server's view had not caught up
	// for.
	checked error
}

// ErrReadAfterWrite is returned by Tx.Get after the first write.
var ErrReadAfterWrite = errors.New("flyerbase: read every document before the first write")

// Get reads a document and records the version it saw (0 if missing). It is
// a strong read: it sees every write committed before it.
func (t *Tx) Get(ctx context.Context, d DocumentRef, opts ...ReadOption) (*Snapshot, error) {
	if len(t.writes) > 0 {
		return nil, ErrReadAfterWrite
	}
	// What a view that is behind shows would lose at the commit.
	opts = append([]ReadOption{Strong()}, opts...)
	if f, ok := t.floors[d.Path]; ok {
		opts = append(opts, MinVersion(f))
	}
	s, err := d.Get(ctx, opts...)
	if err != nil {
		var fe *Error
		if errors.As(err, &fe) && fe.Status == http.StatusServiceUnavailable {
			t.checked = err
		}
		return nil, err
	}
	t.reads[d.Path] = s.Version
	return s, nil
}

// Check asks the server whether every document read is still at the
// version read, checked against the log, and fails with ErrConflict if
// one has moved. Use it before acting on a decision made from reads
// alone; a transaction with writes checks its reads when it commits.
// Inside RunTransaction, return its conflict from fn to run fn again.
func (t *Tx) Check(ctx context.Context) error {
	if len(t.writes) > 0 {
		return errors.New("flyerbase: Check is for a transaction with no writes")
	}
	if len(t.reads) == 0 {
		return nil
	}
	err := t.c.do(ctx, http.MethodPost, "/v1/transactions/commit",
		map[string]any{"reads": t.readList(), "writes": []write{}}, nil, nil)
	if errors.Is(err, ErrConflict) {
		t.checked = err
	}
	return err
}

func (t *Tx) readList() []map[string]any {
	out := make([]map[string]any, 0, len(t.reads))
	for p, v := range t.reads {
		out = append(out, map[string]any{"path": p, "version": v})
	}
	return out
}

func (t *Tx) commit(ctx context.Context) (*CommitResult, error) {
	if len(t.writes) == 0 {
		return &CommitResult{}, nil
	}
	var r CommitResult
	body := map[string]any{"reads": t.readList(), "writes": t.writes}
	if err := t.c.doWrite(ctx, http.MethodPost, "/v1/transactions/commit", body, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// TxOption changes RunTransaction.
type TxOption func(*txConfig)

type txConfig struct{ attempts int }

// MaxAttempts sets how many times fn may run (default 5).
func MaxAttempts(n int) TxOption { return func(c *txConfig) { c.attempts = n } }

// RunTransaction runs fn and commits its writes if every document it
// read is still at the version it read. On a version conflict fn runs
// again, reading at least the version the conflict reported, so it does
// not read a view that has not caught up and lose again. If the view does
// not catch up in time, that attempt is over and fn runs again. Any other
// error from fn ends the transaction with nothing written, except the
// conflict of a Tx.Check, which also runs fn again.
func (c *Client) RunTransaction(ctx context.Context, fn func(ctx context.Context, tx *Tx) error, opts ...TxOption) (*CommitResult, error) {
	cfg := txConfig{attempts: 5}
	for _, o := range opts {
		o(&cfg)
	}
	floors := map[string]int64{}
	for i := 1; ; i++ {
		tx := &Tx{Batch: Batch{c: c}, reads: map[string]int64{}, floors: floors}
		var r *CommitResult
		err := fn(ctx, tx)
		if err != nil && (tx.checked == nil || !errors.Is(err, tx.checked)) {
			return nil, err
		}
		if err == nil {
			r, err = tx.commit(ctx)
		}
		var fe *Error
		behind := err != nil && tx.checked != nil && errors.Is(err, tx.checked)
		if err == nil || (!errors.Is(err, ErrConflict) && !behind) || i >= cfg.attempts {
			return r, err
		}
		if errors.As(err, &fe) && fe.Path != "" && fe.Version > floors[fe.Path] {
			floors[fe.Path] = fe.Version
		}
		backoff := time.Duration(rand.Int64N(int64(min(50*time.Millisecond<<i, time.Second))))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
}

func maskOf(fields Data) []string {
	mask := make([]string, 0, len(fields))
	for k := range fields {
		mask = append(mask, k)
	}
	sort.Strings(mask)
	return mask
}
