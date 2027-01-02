// Package repair corrects the writes a bad function revision made. It finds
// the revision's document events (stamped with functionrevision), replays
// the events that caused them (causationid) through a fixed revision as dry
// runs, and plans correcting writes for the documents where the two differ.
// Corrections are new writes appended to the log, never edits of it, each
// guarded by If-Match on the version the bad revision left, so a document
// someone changed since is reported for a human instead of overwritten.
// See docs/repair.md.
package repair

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Logged is one event read from the log, with its document version (the
// API version: the stream sequence, or seq*shards+shard when sharded).
type Logged struct {
	Version uint64
	Event   *event.Event
}

// Write is one write in a dry-run answer (docs/functions.md#dry-run).
type Write struct {
	Method     string         `json:"method"`
	Path       string         `json:"path"`
	UpdateMask string         `json:"updateMask,omitempty"`
	Body       map[string]any `json:"body,omitempty"`
	// Types names the values in Body that are not plain JSON (ADR-0016).
	Types map[string]string `json:"types,omitempty"`
}

// DryRunner sends a causing event to the fixed revision as a dry run.
type DryRunner func(ctx context.Context, cause *event.Event) ([]Write, error)

// Correction is one write that makes a document what the fixed revision
// would have left.
type Correction struct {
	Path string `json:"path"`
	// Method is PUT (set the whole document) or DELETE.
	Method string         `json:"method"`
	Body   map[string]any `json:"body,omitempty"`
	// Types names the values in Body that are not plain JSON (ADR-0016).
	Types map[string]string `json:"types,omitempty"`
	// IfMatch is the version the correction expects: the bad revision's
	// last write of the document, or the document's last version in the
	// slice for a write the bad revision missed.
	IfMatch uint64 `json:"ifMatch"`
	// BadEvent is the bad revision's last event on the document; the
	// correction is recorded as caused by it. Empty for a missed write.
	BadEvent string `json:"badEvent,omitempty"`
	// Cause is the event the fixed revision reacted to.
	Cause         string `json:"cause"`
	CorrelationID string `json:"correlationId,omitempty"`
	Hops          int    `json:"hops"`
	// Missed is set when the bad revision did not write the document at
	// all but the fixed one does.
	Missed bool `json:"missed,omitempty"`
}

// Conflict is a document the tool will not correct by itself.
type Conflict struct {
	Path     string `json:"path"`
	BadEvent string `json:"badEvent,omitempty"`
	Reason   string `json:"reason"`
}

// SideEffect is an event the bad revision caused outside the database, such
// as a message send or a task; it cannot be repaired by a correcting write.
type SideEffect struct {
	EventID string `json:"eventId"`
	Type    string `json:"type"`
	Subject string `json:"subject,omitempty"`
	Cause   string `json:"cause,omitempty"`
}

// Plan is what a repair would do.
type Plan struct {
	Function    string       `json:"function,omitempty"`
	Revision    string       `json:"revision"`
	Events      int          `json:"events"`    // events read
	BadWrites   int          `json:"badWrites"` // document events by the bad revision
	Causes      int          `json:"causes"`    // distinct events that caused them
	Corrections []Correction `json:"corrections"`
	// Unchanged are documents the fixed revision would have left the same.
	Unchanged   []string     `json:"unchanged,omitempty"`
	Conflicts   []Conflict   `json:"conflicts,omitempty"`
	SideEffects []SideEffect `json:"sideEffects,omitempty"`
	// NotReplayed are causes that could not be replayed, by id.
	NotReplayed map[string]string `json:"notReplayed,omitempty"`
}

// Planner plans a repair of one revision.
type Planner struct {
	// Revision is the bad function revision, as stamped on its events.
	Revision string
	// Function, when set, is also matched against the events' authid.
	Function string
	// Fixed dry-runs a cause through the fixed revision.
	Fixed DryRunner
	// Causes looks up a causing event that is not in the slice, such as a
	// storage event that triggered the function. Optional.
	Causes func(ctx context.Context, id string) (*event.Event, error)
	// Before looks up the last events of documents before a version, by path:
	// the slice may begin later, and an event has the types of its document's
	// values only as they are after it. It leaves out those it doesn't find.
	// Optional.
	Before func(ctx context.Context, versions map[string]uint64) (map[string]*event.Event, error)
}

func (p Planner) bad(e *event.Event) bool {
	return e.FunctionRevision == p.Revision && (p.Function == "" || e.AuthID == p.Function)
}

func isDocument(e *event.Event) bool {
	switch e.Type {
	case event.DocumentCreated, event.DocumentUpdated, event.DocumentDeleted, event.DocumentErased:
		return true
	}
	return false
}

// DocPath is the document an event is about.
func DocPath(e *event.Event) string {
	if e.PartitionKey != "" {
		return e.PartitionKey
	}
	return strings.TrimPrefix(e.Subject, "documents/")
}

type docData struct {
	Old map[string]any `json:"old"`
	New map[string]any `json:"new"`
	// Types are those of the values in New.
	Types map[string]string `json:"types"`
}

func (d docData) after() state { return state{d.New, d.Types} }

func data(e *event.Event) docData {
	var d docData
	dec := json.NewDecoder(bytes.NewReader(e.Data))
	dec.UseNumber() // a float64 would round a large whole number
	_ = dec.Decode(&d)
	if event.Removes(e.Type) {
		d.New, d.Types = nil, nil
	}
	if e.Type == event.DocumentCreated {
		d.Old = nil
	}
	return d
}

type docLog struct {
	events   []Logged
	firstBad int // index into events, -1 when the bad revision never wrote it
	lastBad  int
}

// Plan reads the slice (in log order) and plans the corrections.
func (p Planner) Plan(ctx context.Context, slice []Logged) (*Plan, error) {
	if p.Revision == "" || p.Fixed == nil {
		return nil, fmt.Errorf("repair: a revision and a fixed revision are required")
	}
	plan := &Plan{Function: p.Function, Revision: p.Revision, Events: len(slice), Corrections: []Correction{}}
	byID := map[string]*event.Event{}
	docs := map[string]*docLog{}
	var causeOrder []string
	seenCause := map[string]bool{}
	causesOf := map[string][]string{} // doc -> causes of its bad writes, in order

	for _, l := range slice {
		e := l.Event
		byID[e.ID] = e
		if !isDocument(e) {
			if p.bad(e) {
				plan.SideEffects = append(plan.SideEffects, SideEffect{EventID: e.ID, Type: e.Type, Subject: e.Subject, Cause: e.CausationID})
			}
			continue
		}
		path := DocPath(e)
		d := docs[path]
		if d == nil {
			d = &docLog{firstBad: -1, lastBad: -1}
			docs[path] = d
		}
		d.events = append(d.events, l)
		if !p.bad(e) {
			continue
		}
		plan.BadWrites++
		i := len(d.events) - 1
		if d.firstBad < 0 {
			d.firstBad = i
		}
		d.lastBad = i
		if c := e.CausationID; c != "" && !seenCause[c] {
			seenCause[c] = true
			causeOrder = append(causeOrder, c)
		}
		if c := e.CausationID; c != "" && !containsStr(causesOf[path], c) {
			causesOf[path] = append(causesOf[path], c)
		}
	}
	plan.Causes = len(causeOrder)

	// Replay every cause through the fixed revision.
	fixed := map[string][]Write{} // cause -> writes
	for _, id := range causeOrder {
		cause := byID[id]
		if cause == nil && p.Causes != nil {
			c, err := p.Causes(ctx, id)
			if err != nil {
				return nil, err
			}
			cause = c
		}
		if cause == nil {
			p.notReplayed(plan, id, "the causing event is not in the slice")
			continue
		}
		ws, err := p.Fixed(ctx, cause)
		if err != nil {
			p.notReplayed(plan, id, err.Error())
			continue
		}
		fixed[id] = ws
	}

	// Documents the bad revision wrote.
	paths := sortedKeys(docs)
	before, err := p.before(ctx, docs)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		d := docs[path]
		if d.firstBad < 0 {
			continue
		}
		first, last := d.events[d.firstBad], d.events[d.lastBad]
		if why := p.unreplayed(plan, causesOf[path]); why != "" {
			plan.Conflicts = append(plan.Conflicts, Conflict{Path: path, BadEvent: last.Event.ID, Reason: why})
			continue
		}
		if other := p.otherWriter(d); other != nil {
			plan.Conflicts = append(plan.Conflicts, Conflict{Path: path, BadEvent: last.Event.ID,
				Reason: fmt.Sprintf("changed by %s %s (event %s) after the bad revision wrote it", other.Event.AuthType, other.Event.AuthID, other.Event.ID)})
			continue
		}
		desired := state{doc: data(first.Event).Old}
		unknown := ""
		if d.firstBad > 0 {
			desired.types = data(d.events[d.firstBad-1].Event).Types
		} else if e := before[path]; e != nil {
			desired.types = data(e).Types
		} else if p.Before != nil && mayHaveTypes(desired.doc) {
			unknown = "the log no longer has the change before the bad revision's, which says which of its values are times, bytes, places or references"
		}
		var refused error
		for _, c := range causeOrder {
			for _, w := range fixed[c] {
				if w.Path != path || refused != nil {
					continue
				}
				desired, refused = desired.after(w)
				if m := strings.ToUpper(w.Method); m != "PATCH" {
					unknown = "" // nothing is left of what was there before
				}
			}
		}
		if refused != nil {
			plan.Conflicts = append(plan.Conflicts, Conflict{Path: path, BadEvent: last.Event.ID,
				Reason: "the fixed revision's write can't be made: " + refused.Error()})
			continue
		}
		if unknown != "" {
			plan.Conflicts = append(plan.Conflicts, Conflict{Path: path, BadEvent: last.Event.ID, Reason: unknown})
			continue
		}
		if desired.equal(data(last.Event).after()) {
			plan.Unchanged = append(plan.Unchanged, path)
			continue
		}
		plan.Corrections = append(plan.Corrections, correction(path, desired, last, last.Event.CausationID, byID))
	}

	// Writes the fixed revision makes that the bad one never did.
	for _, c := range causeOrder {
		for _, w := range fixed[c] {
			d := docs[w.Path]
			if d != nil && d.firstBad >= 0 {
				continue
			}
			if d == nil || len(d.events) == 0 {
				plan.Conflicts = append(plan.Conflicts, Conflict{Path: w.Path,
					Reason: fmt.Sprintf("the fixed revision writes it (%s) but the slice has no version of it to guard the write with", w.Method)})
				continue
			}
			last := d.events[len(d.events)-1]
			current := data(last.Event).after()
			desired, err := current.after(w)
			if err != nil {
				plan.Conflicts = append(plan.Conflicts, Conflict{Path: w.Path, Reason: "the fixed revision's write can't be made: " + err.Error()})
				continue
			}
			if desired.equal(current) {
				continue
			}
			corr := correction(w.Path, desired, last, c, byID)
			corr.BadEvent, corr.Missed = "", true
			plan.Corrections = append(plan.Corrections, corr)
		}
	}
	return plan, nil
}

// before finds the events before the bad revision's first writes that aren't in the slice.
func (p Planner) before(ctx context.Context, docs map[string]*docLog) (map[string]*event.Event, error) {
	if p.Before == nil {
		return nil, nil
	}
	ask := map[string]uint64{}
	for path, d := range docs {
		if d.firstBad == 0 && mayHaveTypes(data(d.events[0].Event).Old) {
			ask[path] = d.events[0].Version
		}
	}
	if len(ask) == 0 {
		return nil, nil
	}
	return p.Before(ctx, ask)
}

func correction(path string, desired state, last Logged, cause string, byID map[string]*event.Event) Correction {
	c := Correction{Path: path, Method: "PUT", Body: desired.doc, Types: desired.types, IfMatch: last.Version, BadEvent: last.Event.ID,
		Cause: cause, CorrelationID: last.Event.CorrelationID, Hops: last.Event.Hops}
	if desired.doc == nil {
		c.Method, c.Body = "DELETE", nil
	}
	if ce := byID[cause]; ce != nil {
		c.CorrelationID = ce.CorrelationID
	}
	return c
}

func (p Planner) notReplayed(plan *Plan, id, why string) {
	if plan.NotReplayed == nil {
		plan.NotReplayed = map[string]string{}
	}
	plan.NotReplayed[id] = why
}

func (p Planner) unreplayed(plan *Plan, causes []string) string {
	for _, c := range causes {
		if why, ok := plan.NotReplayed[c]; ok {
			return "cause " + c + " was not replayed: " + why
		}
	}
	return ""
}

// otherWriter is the first event after the bad revision's first write of
// the document by anyone else.
func (p Planner) otherWriter(d *docLog) *Logged {
	for i := d.firstBad + 1; i < len(d.events); i++ {
		if !p.bad(d.events[i].Event) {
			return &d.events[i]
		}
	}
	return nil
}

// state is a document at one time: its fields, nil if it isn't there, and the
// types of the values that plain JSON has none for (ADR-0016).
type state struct {
	doc   map[string]any
	types map[string]string
}

// after is the document after the write w, as the Data API would leave it.
func (s state) after(w Write) (state, error) {
	switch strings.ToUpper(w.Method) {
	case "DELETE":
		return state{}, nil
	case "PUT", "POST":
		types, err := dataapi.AfterSet(w.Types)
		doc := w.Body
		if doc == nil {
			doc = map[string]any{}
		}
		return state{doc, types}, err
	case "PATCH":
		var mask []string
		for _, f := range strings.Split(w.UpdateMask, ",") {
			if f = strings.TrimSpace(f); f != "" {
				mask = append(mask, f)
			}
		}
		doc, types, err := dataapi.AfterUpdate(s.doc, s.types, w.Body, w.Types, mask)
		return state{doc, types}, err
	}
	return s, nil
}

func (s state) equal(o state) bool {
	return (s.doc == nil) == (o.doc == nil) && maps.Equal(s.types, o.types) && same(s.doc, o.doc)
}

// mayHaveTypes reports whether a value in v could be one that plain JSON has no
// type for: those are texts and maps. Without its type a number is still right.
func mayHaveTypes(v any) bool {
	switch v := v.(type) {
	case string:
		return true
	case map[string]any:
		_, lat := v["latitude"]
		_, lng := v["longitude"]
		if lat && lng && len(v) == 2 {
			return true
		}
		for _, x := range v {
			if mayHaveTypes(x) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, mayHaveTypes)
	}
	return false
}

// same compares two values. Two ways to write a number are the same, but not
// whole numbers that only a float64 can't tell apart.
func same(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, same)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, same)
	case json.Number, float64, int:
		x, y := number(a), number(b)
		if x == y {
			return true
		}
		_, errX := x.Int64()
		_, errY := y.Int64()
		if errX == nil && errY == nil {
			return false
		}
		f, errX := x.Float64()
		g, errY := y.Float64()
		return errX == nil && errY == nil && f == g
	}
	return reflect.DeepEqual(a, b)
}

// number is v as JSON writes it, or "" if it is none.
func number(v any) json.Number {
	switch v := v.(type) {
	case json.Number:
		return v
	case float64, int:
		b, err := json.Marshal(v)
		if err == nil {
			return json.Number(b)
		}
	}
	return ""
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]*docLog) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}
