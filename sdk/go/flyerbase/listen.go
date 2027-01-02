package flyerbase

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// WithRealtimeURL sets the realtime gateway's URL for listeners (default:
// the Data API's URL).
func WithRealtimeURL(u string) Option {
	return func(c *Client) { c.realtime = strings.TrimSuffix(u, "/") }
}

// ChangeType says how a document changed in a listener's view.
type ChangeType string

// The kinds of change.
const (
	Added    ChangeType = "added"
	Modified ChangeType = "modified"
	Removed  ChangeType = "removed"
)

// Change is one document's change in a view. Doc has no data when
// removed; NewIndex is its position in the view afterwards (-1: removed).
type Change struct {
	Type     ChangeType
	Doc      *Snapshot
	NewIndex int
}

// View is what a listener holds after an update: every document in order,
// and the changes since the previous View (all added for the first).
type View struct {
	Docs    []*Snapshot
	Changes []Change
	// ReadAt is the log position the view is consistent with.
	ReadAt int64
}

// Listener follows a query or a document. Call Next for each update and
// Close when done. It reconnects by itself after a dropped connection,
// resuming where it was without a new snapshot when nothing changed.
type Listener struct {
	updates chan *View
	failed  chan struct{} // closed once err is set
	err     error
	cancel  context.CancelFunc
	done    chan struct{}
	once    sync.Once
}

// ErrListenerClosed is returned by Next after Close.
var ErrListenerClosed = errors.New("flyerbase: listener closed")

// Next waits for the next update. A refused listener (bad query, no
// permission) returns its *Error; after that, and after Close, Next fails.
func (l *Listener) Next(ctx context.Context) (*View, error) {
	select {
	case v := <-l.updates:
		return v, nil
	case <-l.failed:
		return nil, l.err
	case <-l.done:
		return nil, ErrListenerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops the listener.
func (l *Listener) Close() {
	l.once.Do(func() {
		l.cancel()
		close(l.done)
	})
}

// Listen follows the document: the first View holds it (or nothing if it
// does not exist), and each later one its change.
func (d DocumentRef) Listen(ctx context.Context) *Listener {
	return d.c.listen(ctx, "doc="+url.QueryEscape(d.Path))
}

// Listen follows the query's first page: the first View holds its
// documents, and each later one the changes of one write.
func (q Query) Listen(ctx context.Context) *Listener {
	r := q.req
	params := ""
	if r.Consistency != "" {
		params = "&consistency=" + r.Consistency
	}
	r.MinVersion, r.MinPositions, r.Consistency = 0, nil, ""
	b, _ := json.Marshal(r)
	return q.c.listen(ctx, "query="+url.QueryEscape(string(b))+params)
}

func (c *Client) listen(ctx context.Context, params string) *Listener {
	ctx, cancel := context.WithCancel(ctx)
	l := &Listener{updates: make(chan *View), failed: make(chan struct{}), cancel: cancel, done: make(chan struct{})}
	go c.follow(ctx, l, params)
	return l
}

// follow keeps one SSE connection open after another, applying events to
// the view and handing each update to l.
func (c *Client) follow(ctx context.Context, l *Listener, params string) {
	base := c.realtime
	if base == "" {
		base = c.url
	}
	var (
		lastID  string
		docs    []*Snapshot
		backoff = 250 * time.Millisecond
	)
	send := func(v *View) bool {
		select {
		case l.updates <- v:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for ctx.Err() == nil {
		err := c.stream(ctx, base+"/v1/listen?"+params, &lastID, func(kind string, v *View) bool {
			switch kind {
			case "snapshot":
				docs = v.Docs
				ch := make([]Change, len(docs))
				for i, d := range docs {
					ch[i] = Change{Type: Added, Doc: d, NewIndex: i}
				}
				v.Changes = ch
			case "change":
				docs = applyChanges(docs, v.Changes)
				v.Docs = docs
			}
			backoff = 250 * time.Millisecond
			return send(&View{Docs: append([]*Snapshot(nil), v.Docs...), Changes: v.Changes, ReadAt: v.ReadAt})
		})
		var fe *Error
		if errors.As(err, &fe) && fe.Status >= 400 && fe.Status < 500 {
			l.err = err
			close(l.failed)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

// applyChanges applies one log event's changes together: every changed
// document leaves the view, then the others go in at NewIndex, in order.
func applyChanges(docs []*Snapshot, ch []Change) []*Snapshot {
	changed := map[string]bool{}
	for _, c := range ch {
		changed[c.Doc.Path] = true
	}
	out := make([]*Snapshot, 0, len(docs)+len(ch))
	for _, d := range docs {
		if !changed[d.Path] {
			out = append(out, d)
		}
	}
	in := make([]Change, 0, len(ch))
	for _, c := range ch {
		if c.Type != Removed {
			in = append(in, c)
		}
	}
	sort.SliceStable(in, func(i, j int) bool { return in[i].NewIndex < in[j].NewIndex })
	for _, c := range in {
		i := min(max(c.NewIndex, 0), len(out))
		out = append(out[:i], append([]*Snapshot{c.Doc}, out[i:]...)...)
	}
	return out
}

type wireDoc struct {
	Path    string `json:"path"`
	Data    Data   `json:"data"`
	Version int64  `json:"version"`
	// Types names the values that are not plain JSON, by their paths.
	Types map[string]string `json:"types"`
}

func (c *Client) snapshot(w wireDoc, exists bool) (*Snapshot, error) {
	if err := c.decodeData(w.Data, w.Types); err != nil {
		return nil, err
	}
	return &Snapshot{Path: w.Path, Data: w.Data, Version: w.Version, Exists: exists}, nil
}

// stream reads one SSE connection. It calls emit with "snapshot" for a new
// view and "change" for the changes of one log event, and returns when the
// connection ends, emit returns false, or the gateway asks for a new one.
func (c *Client) stream(ctx context.Context, u string, lastID *string, emit func(kind string, v *View) bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if *lastID != "" {
		req.Header.Set("Last-Event-ID", *lastID)
	}
	if c.token != nil {
		tok, err := c.token(ctx)
		if err != nil {
			return err
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		e := &Error{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
		var body struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &body) == nil && body.Error != "" {
			e.Message = body.Error
		}
		return e
	}
	var pending []Change
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	var id, kind string
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if line != "" {
			field, val, _ := strings.Cut(line, ":")
			val = strings.TrimPrefix(val, " ")
			switch field {
			case "id":
				id = val
			case "event":
				kind = val
			case "data":
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(val)
			}
			continue
		}
		if data.Len() == 0 {
			continue
		}
		raw := data.String()
		data.Reset()
		ev := kind
		kind = ""
		switch ev {
		case "snapshot":
			var s struct {
				Documents []wireDoc `json:"documents"`
			}
			if err := json.Unmarshal([]byte(raw), &s); err != nil {
				return err
			}
			*lastID = id
			pending = nil
			v := &View{ReadAt: position(id)}
			for _, d := range s.Documents {
				s, err := c.snapshot(d, true)
				if err != nil {
					return err
				}
				v.Docs = append(v.Docs, s)
			}
			if !emit("snapshot", v) {
				return ctx.Err()
			}
		case "change":
			var ch struct {
				wireDoc
				Type     ChangeType `json:"type"`
				NewIndex *int       `json:"newIndex"`
				More     bool       `json:"more"`
			}
			if err := json.Unmarshal([]byte(raw), &ch); err != nil {
				return err
			}
			*lastID = id
			ni := -1
			if ch.NewIndex != nil {
				ni = *ch.NewIndex
			}
			doc, err := c.snapshot(ch.wireDoc, ch.Type != Removed)
			if err != nil {
				return err
			}
			if ch.Type == Removed {
				doc.Data = nil
			}
			pending = append(pending, Change{Type: ch.Type, Doc: doc, NewIndex: ni})
			if ch.More {
				continue
			}
			v := &View{Changes: pending, ReadAt: position(id)}
			pending = nil
			if !emit("change", v) {
				return ctx.Err()
			}
		case "sync", "expired":
			*lastID = id
			if ev == "expired" {
				return nil
			}
		case "reset":
			*lastID = ""
			return nil
		}
	}
	return sc.Err()
}

// position is an event id as one log position: on a sharded database a
// query listener's ids hold one sequence per shard, and every shard has
// passed min * shards (ADR-0013).
func position(id string) int64 {
	if !strings.Contains(id, ".") {
		n, _ := strconv.ParseInt(id, 10, 64)
		return n
	}
	parts := strings.Split(id, ".")
	lo := int64(-1)
	for _, p := range parts {
		n, _ := strconv.ParseInt(p, 10, 64)
		if lo < 0 || n < lo {
			lo = n
		}
	}
	return lo * int64(len(parts))
}
