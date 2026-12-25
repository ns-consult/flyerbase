package problems

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseParts(t *testing.T) {
	got, err := ParseParts("parts.yaml", []byte(`
- title: " Export a list as CSV "
  wants: |
    A CSV file has every row of the list.
- title: Export in the background
  wants: The page stays usable while a file is made.
  after: [1]
- title: Tell people when it is ready
  wants: Whoever asked for a file gets a message.
  after: [2, 1, 2]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []Part{
		{Title: "Export a list as CSV", Wants: "A CSV file has every row of the list."},
		{Title: "Export in the background", Wants: "The page stays usable while a file is made.", After: []int{1}},
		{Title: "Tell people when it is ready", Wants: "Whoever asked for a file gets a message.", After: []int{1, 2}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	// An agent may as well write it as JSON.
	if got, err = ParseParts("-", []byte(`[{"title": "One", "wants": "First."}, {"title": "Two", "wants": "Second.", "after": [1]}]`)); err != nil || len(got) != 2 || got[1].Title != "Two" {
		t.Errorf("as JSON: %+v, %v", got, err)
	}
}

func TestPartsMistakes(t *testing.T) {
	many := strings.Repeat("- {title: T, wants: w}\n", MaxParts+1)
	for _, c := range []struct{ name, file, want string }{
		{"nothing", "", "p.yaml: parts: an item is made in 2 parts at least"},
		{"one", "- {title: All, wants: all of it}", "p.yaml: parts: an item is made in 2 parts at least"},
		{"too many", many, "p.yaml: parts: these are 7, and an item is made in 6 at most. Put some together: one that is still too big can be made in parts of its own"},
		{"no list", "title: A", "p.yaml: parts: want a list of parts, each with a title, what it wants, and after, the numbers of those that come first, if any do: "},
		{"a field that it doesn't know", "- {title: A, wants: a}\n- {title: B, wants: b, before: [1]}", "p.yaml: parts: want a list of parts, "},
		{"no title", "- {title: A, wants: a}\n- {wants: b}", "p.yaml: parts: part 2: item: it has no title: say in a few words what you want"},
		{"nothing wanted", "- {title: A}\n- {title: B, wants: b}", "p.yaml: parts: part 1: item: it is only a title: say what should be true once it is done"},
		{"the same title", "- {title: A, wants: a}\n- {title: B, wants: b}\n- {title: a, wants: c}", "p.yaml: parts: parts 1 and 3 have the same title"},
		{"the same words", "- {title: A, wants: a}\n- {title: B, wants: \" a \"}", "p.yaml: parts: parts 1 and 2 ask for the same"},
		{"after itself", "- {title: A, wants: a}\n- {title: B, wants: b, after: [2]}", "p.yaml: parts: part 2 can't come after part 2, only after one that stands before it in the list"},
		{"after a later one", "- {title: A, wants: a, after: [2]}\n- {title: B, wants: b}", "p.yaml: parts: part 1 can't come after part 2, only after one that stands before it in the list"},
		{"after part 0", "- {title: A, wants: a}\n- {title: B, wants: b, after: [0]}", "p.yaml: parts: part 2 can't come after part 0, only after one that stands before it in the list"},
	} {
		got, err := ParseParts("p.yaml", []byte(c.file))
		if !errors.Is(err, ErrParts) || got != nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %+v, %v; want an error that begins %q", c.name, got, err, c.want)
		}
	}
}
