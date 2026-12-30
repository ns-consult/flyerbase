package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// dataHistory asks a database's commit log what happened to a document.
type dataHistory struct {
	nats    string
	scope   subject.Scope
	shards  int
	path    string
	version *uint64 // print the document as it was then, instead of the list
}

// dataEvent is the data of a document's event.
type dataEvent struct {
	Old   map[string]any    `json:"old"`
	New   map[string]any    `json:"new"`
	Types map[string]string `json:"types"` // of the values in New (ADR-0016)
}

// dataPastChange is one change in the list.
type dataPastChange struct {
	Version uint64   `json:"version"`
	Time    string   `json:"time"`
	Change  string   `json:"change"`
	By      dataBy   `json:"by"`
	Fields  []string `json:"fields"`
}

// dataBy is who made a change.
type dataBy struct {
	Type       event.AuthType `json:"type"`
	ID         string         `json:"id,omitempty"`
	OnBehalfOf string         `json:"onBehalfOf,omitempty"`
}

func (b dataBy) String() string {
	s := string(b.Type)
	if b.ID != "" {
		s += " " + b.ID
	}
	if b.OnBehalfOf != "" {
		s += " for " + b.OnBehalfOf
	}
	return onOneLine(s)
}

// history prints the changes of a document that the log still has, or the
// document as it was after one of them.
func (h dataHistory) history(ctx context.Context, stdout, stderr io.Writer, asJSON bool) error {
	var out bytes.Buffer
	later := false
	err := h.ask(ctx, func(ctx context.Context, h dataHistory, _ jetstream.JetStream, logs *commitlog.Sharded) (err error) {
		if h.version != nil {
			return h.document(ctx, &out, logs, asJSON)
		}
		later, err = h.list(ctx, &out, logs, asJSON)
		return err
	})
	if err != nil {
		return err
	}
	if later && !asJSON {
		path, _, _ := dataPath(h.path) // ask has checked it
		if _, err := fmt.Fprintf(stderr, "flyerbase data: the list of %s begins later than the document: the log no longer has its first changes\n", onOneLine(path)); err != nil {
			return err
		}
	}
	_, err = stdout.Write(out.Bytes())
	return err
}

// ask connects and calls fn with the database's log, and with h, whose path is written
// in the usual way then. What it returns is an error for people.
func (h dataHistory) ask(ctx context.Context, fn func(context.Context, dataHistory, jetstream.JetStream, *commitlog.Sharded) error) error {
	path, _, err := dataPath(h.path)
	if err != nil {
		return err
	}
	h.path = path
	// All that can be wrong with the names is found before anybody is asked.
	shard, err := h.scope.ShardFor(path, h.shards)
	if err != nil {
		return err
	}
	if _, err := shard.Document(path); err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	nc, err := natsconn.Connect(h.nats, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		// Nobody answers a request that the server refuses: this is all that is heard of it.
		if errors.Is(err, nats.ErrPermissionViolation) {
			cancel(err)
		}
	}))
	if e := (*url.Error)(nil); errors.As(err, &e) {
		// That error has the whole address in it, with the password.
		return errors.New("nats: the address isn't one like nats://localhost:4222")
	}
	if err != nil {
		return natsError(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return natsError(err)
	}
	logs, err := commitlog.NewSharded(js, h.scope, h.shards, 0, 0)
	if err != nil {
		return err
	}
	if err = logs.Check(ctx, path); err == nil {
		err = fn(ctx, h, js, logs)
	}
	switch said := (*dataNoHistory)(nil); {
	case err == nil:
		return nil
	case errors.As(err, &said):
		return err
	case errors.Is(err, commitlog.ErrNoLog):
		shards := "one shard"
		if h.shards > 1 {
			shards = fmt.Sprintf("%d shards", h.shards)
		}
		return fmt.Errorf("there is no log of the database %s in project %s, environment %s, with %s (-database, -project, -env and -shards say which)",
			h.scope.Database, h.scope.Project, h.scope.Env, shards)
	}
	if refused := context.Cause(ctx); refused != nil {
		err = refused
	}
	return natsError(err)
}

// natsError names NATS in an error once: many of the client's own do.
func natsError(err error) error {
	if strings.HasPrefix(err.Error(), "nats: ") {
		return err
	}
	return fmt.Errorf("nats: %w", err)
}

// dataNoHistory says that the log has no answer.
type dataNoHistory struct{ words string }

func (e *dataNoHistory) Error() string { return e.words }

func (h dataHistory) no(format string, args ...any) error {
	return &dataNoHistory{onOneLine(h.path) + " " + fmt.Sprintf(format, args...)}
}

func (h dataHistory) neverThere() error {
	return h.no("was never there: the log of the database %s in project %s, environment %s, has nothing of it", h.scope.Database, h.scope.Project, h.scope.Env)
}

// list prints what the log has of the document, and reports whether earlier
// changes are gone from there.
func (h dataHistory) list(ctx context.Context, w io.Writer, logs *commitlog.Sharded, asJSON bool) (later bool, err error) {
	changes, err := h.changes(ctx, logs)
	if err != nil {
		return false, err
	}
	later = changes[0].Change != "created"
	if asJSON {
		return later, dataPrint(w, struct {
			Path        string           `json:"path"`
			BeginsLater bool             `json:"beginsLater"`
			Changes     []dataPastChange `json:"changes"`
		}{h.path, later, changes}, "")
	}
	for _, c := range changes {
		names := make([]string, len(c.Fields))
		for i, f := range c.Fields {
			if names[i], err = dataFieldName(f); err != nil {
				return false, err
			}
		}
		if _, err := fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", c.Version, c.Time, c.Change, c.By, strings.Join(names, ", ")); err != nil {
			return false, err
		}
	}
	return later, nil
}

// changes reads all of the document's changes that are in the log, at least one.
func (h dataHistory) changes(ctx context.Context, logs *commitlog.Sharded) ([]dataPastChange, error) {
	log, err := logs.Log(h.path)
	if err != nil {
		return nil, err
	}
	for {
		// Only up to here, or a document that changes all the time has no end.
		_, last, _, err := log.Latest(ctx, h.path)
		if err != nil {
			return nil, err
		}
		if last == 0 {
			return nil, h.neverThere()
		}
		var changes []dataPastChange
		var first uint64
		var types map[string]map[string]string // after the change before
		for seq := uint64(0); seq < last; {
			ev, at, found, err := log.Next(ctx, h.path, seq+1)
			if err != nil {
				return nil, err
			}
			if !found || at > last {
				break
			}
			d, err := h.data(ev, at)
			if err != nil {
				return nil, err
			}
			after := dataTypes(d.Types)
			if len(changes) == 0 {
				first, types = at, after
			}
			changes = append(changes, dataPastChange{
				Version: h.encode(at), Time: dataTime(ev), Change: dataWhat(ev),
				By:     dataBy{Type: ev.AuthType, ID: ev.AuthID, OnBehalfOf: ev.OnBehalfOf},
				Fields: d.changed(types, after),
			})
			seq, types = at, after
		}
		// Compaction or an erasure can have taken changes away meanwhile. A list
		// with a hole in it that nobody sees would be wrong, so read it again.
		_, now, found, err := log.Next(ctx, h.path, 1)
		if err != nil {
			return nil, err
		}
		if found && len(changes) > 0 && now == first {
			return changes, nil
		}
	}
}

// change is the document's event at h.version, or its newest one without a version,
// and its sequence.
func (h dataHistory) change(ctx context.Context, logs *commitlog.Sharded) (*event.Event, uint64, error) {
	log, err := logs.Log(h.path)
	if err != nil {
		return nil, 0, err
	}
	if h.version != nil {
		// Another sequence than the version's is another shard's.
		if v := commitlog.DecodeVersion(*h.version, h.shards); v.Seq > 0 && h.encode(v.Seq) == *h.version {
			ev, at, found, err := log.Next(ctx, h.path, v.Seq)
			if err != nil || found && at == v.Seq {
				return ev, at, err
			}
		}
	}
	ev, last, _, err := log.Latest(ctx, h.path)
	switch {
	case err != nil:
		return nil, 0, err
	case last == 0:
		return nil, 0, h.neverThere()
	case h.version != nil:
		return nil, 0, h.noVersion(*h.version)
	}
	return ev, last, nil
}

func (h dataHistory) noVersion(v uint64) error {
	return h.no("has no version %d in the log. To see which it has: flyerbase data history %s", v, onOneLine(h.path))
}

// document prints the document as it was after the change h.version.
func (h dataHistory) document(ctx context.Context, w io.Writer, logs *commitlog.Sharded, asJSON bool) error {
	ev, seq, err := h.change(ctx, logs)
	if err != nil {
		return err
	}
	if event.Removes(ev.Type) {
		return h.no("was %s at version %d, so there is nothing to print", dataWhat(ev), *h.version)
	}
	d, err := h.data(ev, seq)
	if err != nil {
		return err
	}
	if d.New == nil {
		d.New = map[string]any{}
	}
	if !asJSON {
		return dataPrint(w, d.New, "  ")
	}
	return dataPrint(w, struct {
		Path       string            `json:"path"`
		Version    uint64            `json:"version"`
		UpdateTime string            `json:"updateTime"`
		Data       map[string]any    `json:"data"`
		Types      map[string]string `json:"types,omitempty"`
	}{h.path, *h.version, dataTime(ev), d.New, d.Types}, "")
}

// encode is the API's version for a sequence in the log of the document's shard.
func (h dataHistory) encode(seq uint64) uint64 {
	k, _ := subject.ShardOf(h.path, h.shards) // checked by history
	return commitlog.Version{Shard: k, Seq: seq}.Encode(h.shards)
}

func (h dataHistory) data(ev *event.Event, seq uint64) (d dataEvent, err error) {
	if len(ev.Data) == 0 || ev.Type == event.DocumentErased {
		return d, nil
	}
	if err := dataDecode(ev.Data, &d); err != nil {
		return d, h.no("has a change in the log, version %d, that can't be read: %v", h.encode(seq), err)
	}
	return d, nil
}

func dataTime(ev *event.Event) string { return ev.Time.UTC().Format(time.RFC3339Nano) }

// dataWhat is what an event did to its document. Some collections have types of
// their own for a new document.
func dataWhat(ev *event.Event) string {
	switch ev.Type {
	case event.DocumentUpdated:
		return "changed"
	case event.DocumentDeleted:
		return "deleted"
	case event.DocumentErased:
		return "erased"
	}
	return "created"
}

// changed has the names of the fields that aren't the same after the event,
// sorted. before and after are the types of the values, by field.
func (d dataEvent) changed(before, after map[string]map[string]string) []string {
	fields := []string{}
	for f, v := range d.New {
		if old, ok := d.Old[f]; !ok || !dataSame(old, v) || !maps.Equal(before[f], after[f]) {
			fields = append(fields, f)
		}
	}
	for f := range d.Old {
		if _, ok := d.New[f]; !ok {
			fields = append(fields, f)
		}
	}
	slices.Sort(fields)
	return fields
}

// dataTypes sorts a type map by the top-level field that a value is in. Two ways
// to write the same path are one.
func dataTypes(types map[string]string) map[string]map[string]string {
	by := map[string]map[string]string{}
	for k, t := range types {
		segs, err := query.TypePath(k)
		if err != nil || len(segs) == 0 {
			continue // the Data API takes no such key
		}
		if by[segs[0]] == nil {
			by[segs[0]] = map[string]string{}
		}
		by[segs[0]][query.FormatTypePath(segs)] = t
	}
	return by
}

// dataSame compares two values that dataDecode has read.
func dataSame(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, dataSame)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, dataSame)
	case json.Number:
		b, ok := b.(json.Number)
		return ok && (a == b || dataNumber(a) == dataNumber(b))
	}
	return reflect.DeepEqual(a, b)
}

// dataNumber writes a number in one way, with all its digits: 1.50, 15e-1 and
// 1.5 are the same. A big.Rat of 1e999999999 would need all of the memory.
func dataNumber(n json.Number) string {
	mantissa, exponent, _ := strings.Cut(strings.ToLower(n.String()), "e")
	mantissa, minus := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	e := int64(0)
	if exponent != "" {
		var err error
		if e, err = strconv.ParseInt(exponent, 10, 32); err != nil {
			return n.String()
		}
	}
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0"
	}
	short := strings.TrimRight(digits, "0")
	e += int64(len(digits) - len(short) - len(fraction))
	if minus {
		short = "-" + short
	}
	return short + "e" + strconv.FormatInt(e, 10)
}

// dataFieldName is a field's name for people: as it is if that can't be mistaken
// for anything else, else as a JSON string.
func dataFieldName(name string) (string, error) {
	plain := name != "" && (name[0] < '0' || name[0] > '9')
	for _, r := range name {
		plain = plain && (r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	}
	if plain {
		return name, nil
	}
	var b strings.Builder
	err := dataPrint(&b, name, "")
	return strings.TrimSuffix(b.String(), "\n"), err
}
