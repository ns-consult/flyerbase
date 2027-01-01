package dispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// validateFields refuses field names that aren't valid, and fields where the
// events are not about documents.
func (t Trigger) validateFields() error {
	if len(t.Fields) == 0 {
		return nil
	}
	kind := ""
	switch tok := strings.Split(t.Filter, "."); {
	case t.Schedule != nil:
		kind = "schedule"
	case t.Queue != "":
		kind = "queue"
	case len(tok) > 3 && tok[0] == subject.Root && tok[3] != "db":
		kind = map[string]string{"bucket": "storage", "obj": "storage", "schedule": "schedule", "task": "queue", "config": "flag", "auth": "user"}[tok[3]]
		if kind == "" {
			kind = tok[3]
		}
	}
	if kind != "" {
		return fmt.Errorf("trigger %s: fields: only a document has fields, and this is a %s trigger", t.Name, kind)
	}
	for _, f := range t.Fields {
		if _, err := query.FieldPath(f); err != nil {
			return fmt.Errorf("trigger %s: fields: %w", t.Name, err)
		}
	}
	return nil
}

// fieldPaths is Fields, each as its segments.
func (t Trigger) fieldPaths() [][]string {
	var out [][]string
	for _, f := range t.Fields {
		if segs, err := query.FieldPath(f); err == nil { // validate has checked it
			out = append(out, segs)
		}
	}
	return out
}

// fits says of an event's subject whether its document fits Path.
func (t Trigger) fits() func(subj string) bool {
	if t.Path == "" {
		return func(string) bool { return true }
	}
	match := subject.PathMatcher(t.Path)
	return func(subj string) bool {
		_, path, err := subject.ParseDocument(subj)
		return err != nil || match(path)
	}
}

// passes says of a message whether the function gets it as far as its fields
// and its path go, and whether a user is new. It is nil for a trigger that takes all of its
// types.
func (t Trigger) passes() func(jetstream.Msg) bool {
	fields := t.fieldPaths()
	if len(fields) == 0 && t.Path == "" && !slices.Contains(t.Types, event.UserCreated) {
		return nil
	}
	fits := t.fits()
	return func(m jetstream.Msg) bool {
		if !fits(m.Subject()) {
			return false
		}
		var ev event.Event
		if err := json.Unmarshal(m.Data(), &ev); err != nil || ev.ID == "" || ev.Type == "" {
			return true // handle knows what to do with it
		}
		if len(t.Types) > 0 && !slices.Contains(t.Types, ev.Type) {
			return false
		}
		if ev.Type == event.UserCreated && ev.Imported {
			return false // else moving an app here would welcome everybody again
		}
		return len(fields) == 0 || fieldsChanged(&ev, fields)
	}
}

// fieldsChanged says whether one of the fields is different after the event.
// Before a document is created, and after it is deleted, it has none.
func fieldsChanged(ev *event.Event, fields [][]string) bool {
	if ev.Type == event.DocumentErased {
		return true // it doesn't say what was in the document
	}
	var d event.DocumentData
	if len(ev.Data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(ev.Data))
		dec.UseNumber() // a float64 takes two large numbers for the same
		if err := dec.Decode(&d); err != nil {
			return true
		}
	}
	if event.Removes(ev.Type) {
		d.New = nil
	}
	for _, path := range fields {
		before, had := fieldAt(d.Old, path)
		after, has := fieldAt(d.New, path)
		if had != has || had && !sameValue(before, after) {
			return true
		}
	}
	// The Data API makes no event of a write that changes nothing. So if every
	// value reads as before, one that was written has another type now, such as
	// a timestamp that was a string. The event only has the types after it.
	if len(d.Types) == 0 || !sameValue(d.Old, d.New) {
		return false
	}
	return slices.ContainsFunc(fields, func(path []string) bool {
		return slices.Contains(d.UpdateMask, path[0]) && // which has the names of top-level fields
			slices.ContainsFunc(slices.Collect(maps.Keys(d.Types)), func(typed string) bool { return overlaps(typed, path) })
	})
}

// overlaps says whether one of a value's path and a field is in the other, or
// they are the same.
func overlaps(typed string, path []string) bool {
	segs, err := query.FieldPath(typed)
	if err != nil {
		return typed == path[0] || strings.HasPrefix(typed, path[0]+".") // one with a position in a list, such as tags.0
	}
	n := min(len(segs), len(path))
	return slices.Equal(segs[:n], path[:n])
}

func fieldAt(doc map[string]any, path []string) (any, bool) {
	for i, seg := range path {
		v, ok := doc[seg]
		if !ok || i == len(path)-1 {
			return v, ok
		}
		if doc, ok = v.(map[string]any); !ok {
			return nil, false
		}
	}
	return nil, false
}

// sameValue compares two values as JSON has them. 1.50 and 1.5 are the same.
func sameValue(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, sameValue)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, sameValue)
	case json.Number:
		b, ok := b.(json.Number)
		return ok && (a == b || oneForm(a) == oneForm(b))
	}
	return a == b
}

// oneForm writes a number in one way, with all of its digits.
func oneForm(n json.Number) string {
	mantissa, exp, _ := strings.Cut(strings.ToLower(n.String()), "e")
	mantissa, minus := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	e := 0
	if exp != "" {
		var err error
		if e, err = strconv.Atoi(exp); err != nil {
			return n.String()
		}
	}
	digits := strings.TrimLeft(whole+fraction, "0")
	e -= len(fraction)
	short := strings.TrimRight(digits, "0")
	if e += len(digits) - len(short); short == "" {
		return "0"
	}
	if minus {
		short = "-" + short
	}
	return short + "e" + strconv.Itoa(e)
}
