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
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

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
}

func data(e *event.Event) docData {
	var d docData
	_ = json.Unmarshal(e.Data, &d)
	if event.Removes(e.Type) {
		d.New = nil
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
		desired := data(first.Event).Old
		for _, c := range causeOrder {
			for _, w := range fixed[c] {
				if w.Path == path {
					desired = Apply(desired, w)
				}
			}
		}
		current := data(last.Event).New
		if equalDoc(desired, current) {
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
			desired := Apply(data(last.Event).New, w)
			if equalDoc(desired, data(last.Event).New) {
				continue
			}
			corr := correction(w.Path, desired, last, c, byID)
			corr.BadEvent, corr.Missed = "", true
			plan.Corrections = append(plan.Corrections, corr)
		}
	}
	return plan, nil
}

func correction(path string, desired map[string]any, last Logged, cause string, byID map[string]*event.Event) Correction {
	c := Correction{Path: path, Method: "PUT", Body: desired, IfMatch: last.Version, BadEvent: last.Event.ID,
		Cause: cause, CorrelationID: last.Event.CorrelationID, Hops: last.Event.Hops}
	if desired == nil {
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

// Apply returns doc after the write w. A PATCH with an update mask sets
// the named dotted fields from the body and removes those the body lacks;
// without a mask it merges the body's top-level fields.
func Apply(doc map[string]any, w Write) map[string]any {
	switch strings.ToUpper(w.Method) {
	case "DELETE":
		return nil
	case "PUT", "POST":
		return clone(w.Body)
	case "PATCH":
		body := clone(w.Body)
		out := clone(doc)
		if out == nil {
			out = map[string]any{}
		}
		if w.UpdateMask == "" {
			for k, v := range body {
				out[k] = v
			}
			return out
		}
		for _, f := range strings.Split(w.UpdateMask, ",") {
			if f = strings.TrimSpace(f); f == "" {
				continue
			}
			if v, ok := lookup(body, f); ok {
				setPath(out, f, v)
			} else {
				deletePath(out, f)
			}
		}
		return out
	}
	return doc
}

func lookup(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, k := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func setPath(m map[string]any, path string, v any) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[keys[len(keys)-1]] = v
}

func deletePath(m map[string]any, path string) {
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, keys[len(keys)-1])
}

// clone deep-copies a document through JSON, which is also how both sides
// of a comparison are normalized (numbers become float64).
func clone(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func equalDoc(a, b map[string]any) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return reflect.DeepEqual(clone(a), clone(b))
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
