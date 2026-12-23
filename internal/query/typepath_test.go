package query

import (
	"slices"
	"testing"
)

func TestTypePath(t *testing.T) {
	for k, want := range map[string][]string{
		"log.1":           {"log", "1"},
		"a.`b.c`.2":       {"a", "b.c", "2"},
		"`x\\`y`.10":      {"x`y", "10"},
		"plain":           {"plain"},
		"m.`1`":           {"m", "1"},
		"`sp ace`.0.deep": {"sp ace", "0", "deep"},
	} {
		got, err := TypePath(k)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("TypePath(%q) = %q, %v; want %q", k, got, err, want)
			continue
		}
		if back, _ := TypePath(FormatTypePath(got)); !slices.Equal(back, want) {
			t.Errorf("round trip of %q: %q", k, back)
		}
	}
	if got := FormatTypePath([]string{"a", "1", "b c"}); got != "a.1.`b c`" {
		t.Errorf("FormatTypePath = %q", got)
	}
}
