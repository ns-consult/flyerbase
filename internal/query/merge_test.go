package query

import (
	"strings"
	"testing"
)

// Declared indexes that end in a query's orders serve it together, as in Firestore.
func TestIndexesServeAQueryTogether(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(`{"indexes":[
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"a"},{"fieldPath":"t","order":"DESCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"b","order":"DESCENDING"},{"fieldPath":"t","order":"DESCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"c"},{"fieldPath":"t","order":"ASCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"d"},{"fieldPath":"e"},{"fieldPath":"t","order":"DESCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"f"},{"fieldPath":"u"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"a"},{"fieldPath":"t","order":"DESCENDING"},{"fieldPath":"u"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"b"},{"fieldPath":"t","order":"DESCENDING"},{"fieldPath":"u","order":"DESCENDING"}]},
	  {"collectionGroup":"tasks","fields":[{"fieldPath":"g"},{"fieldPath":"t","order":"DESCENDING"},{"fieldPath":"u"}]},
	  {"collectionGroup":"tasks","queryScope":"COLLECTION_GROUP","fields":[{"fieldPath":"a"},{"fieldPath":"t"}]},
	  {"collectionGroup":"notes","fields":[{"fieldPath":"z"},{"fieldPath":"t"}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		eq, order string // fields; an order with - is descending
		group, ok bool
	}{
		{eq: "a", order: "-t", ok: true},
		{eq: "a b", order: "-t", ok: true},
		{eq: "a c", order: "-t", ok: true},
		{eq: "a b c", order: "-t", ok: true},
		{eq: "a b c", order: "t", ok: true},
		{eq: "a d e", order: "-t", ok: true},
		{eq: "d e", order: "-t", ok: true},
		{eq: "a d", order: "-t"}, // the index of d has e too
		{eq: "a f", order: "-t"}, // f's is of another order
		{eq: "a z", order: "-t"}, // z's is of another collection
		{eq: "a h", order: "-t"}, // there is none of h
		{eq: "a g", order: "-t u", ok: true},
		{eq: "a b", order: "-t u"}, // b's goes another way for u
		{eq: "a b", order: "-t -u"},
		{eq: "a", order: "t", group: true, ok: true},
		{eq: "a b", order: "t", group: true}, // b's is of single collections
	} {
		q := Query{Collection: "tasks"}
		if c.group {
			q = Query{CollectionGroup: "tasks"}
		}
		for _, f := range strings.Fields(c.eq) {
			q.Where = append(q.Where, Filter{Field: f, Op: "==", Value: 1})
		}
		for _, f := range strings.Fields(c.order) {
			o := Order{Field: strings.TrimPrefix(f, "-")}
			if o.Field != f {
				o.Direction = "desc"
			}
			q.OrderBy = append(q.OrderBy, o)
		}
		if err := CheckIndexes(q, ixs); (err == nil) != c.ok {
			t.Errorf("%s by %s (group %v): %v", c.eq, c.order, c.group, err)
		} else if err != nil && !strings.Contains(err.Error(), "tasks (a ASCENDING, ") {
			t.Errorf("%s by %s: the error doesn't name the index: %v", c.eq, c.order, err)
		}
	}

	// A range is an order, and each alternative of an "in" counts.
	eq := func(f string) Filter { return Filter{Field: f, Op: "==", Value: 1} }
	desc := []Order{{Field: "t", Direction: "desc"}}
	for _, q := range []Query{
		{Collection: "tasks", Where: []Filter{eq("a"), eq("b"), {Field: "t", Op: ">", Value: 5}}},
		{Collection: "tasks", Where: []Filter{eq("a"), {Field: "b", Op: "in", Value: []any{1, 2}}}, OrderBy: desc},
	} {
		if err := CheckIndexes(q, ixs); err != nil {
			t.Errorf("%+v: %v", q, err)
		}
	}
	either := Query{Collection: "tasks", OrderBy: desc, Where: []Filter{eq("a"), {Or: []Filter{eq("b"), eq("h")}}}}
	if err := CheckIndexes(either, ixs); err == nil || !strings.Contains(err.Error(), "(a ASCENDING, h ASCENDING, t DESCENDING)") {
		t.Errorf("an alternative without an index: %v", err)
	}
}
