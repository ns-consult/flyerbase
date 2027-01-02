package dataapi

import (
	"maps"
	"reflect"
	"testing"
)

func TestNestFields(t *testing.T) {
	type m = map[string]any
	for name, c := range map[string]struct {
		data m
		mask []string
		want m
	}{
		"nested already":              {m{"a": m{"b": 1}}, []string{"a.b"}, m{"a": m{"b": 1}}},
		"a path":                      {m{"a.b": 1, "c": 2}, []string{"a.b", "c"}, m{"a": m{"b": 1}, "c": 2}},
		"two in one map":              {m{"a.b": 1, "a.c.d": 2}, []string{"a.b", "a.c.d"}, m{"a": m{"b": 1, "c": m{"d": 2}}}},
		"beside its map":              {m{"a": m{"x": 1}, "a.b": 2}, []string{"a", "a.b"}, m{"a": m{"x": 1, "b": 2}}},
		"quoted":                      {m{"`x.y`": 1, "a.`b c`": 2}, []string{"`x.y`", "a.`b c`"}, m{"x.y": 1, "a": m{"b c": 2}}},
		"null is a value":             {m{"a.b": nil}, []string{"a.b"}, m{"a": m{"b": nil}}},
		"removed":                     {m{"c": 1}, []string{"a.b", "c"}, m{"c": 1}},
		"not in the mask":             {m{"a.b": 1}, []string{"c"}, m{"a.b": 1}},
		"a field of that name":        {m{"a.b": 1}, []string{"`a.b`"}, m{"a.b": 1}},
		"a field of that name, and b": {m{"a.b": 1}, []string{"a.b", "`a.b`"}, m{"a.b": 1}},
	} {
		before := maps.Clone(c.data)
		if got := nestFields(c.data, c.mask); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if !reflect.DeepEqual(c.data, before) {
			t.Errorf("%s: the data it was given changed to %v", name, c.data)
		}
	}
}
