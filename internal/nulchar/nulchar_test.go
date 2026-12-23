package nulchar

import (
	"reflect"
	"testing"
)

func TestNUL(t *testing.T) {
	for _, c := range []struct {
		in, clean any
		has       bool
	}{
		{"a\x00b\x00", "a\uFFFDb\uFFFD", true},
		{`a\u0000`, `a\u0000`, false}, // the six characters, not a NUL
		{nil, nil, false},
		{1.5, 1.5, false},
		{[]any{"a", []any{"\x00"}}, []any{"a", []any{"\uFFFD"}}, true},
		{map[string]any{"a": map[string]any{"k\x00": true}}, map[string]any{"a": map[string]any{"k\uFFFD": true}}, true},
		{map[string]any{"a": []any{}, "b": "c"}, map[string]any{"a": []any{}, "b": "c"}, false},
	} {
		if got := In(c.in); got != c.has {
			t.Errorf("In(%q) = %v", c.in, got)
		}
		if got := CleanValue(c.in); !reflect.DeepEqual(got, c.clean) {
			t.Errorf("CleanValue(%q) = %q, want %q", c.in, got, c.clean)
		}
	}
}
