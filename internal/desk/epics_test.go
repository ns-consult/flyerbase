package desk

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// The owner groups tasks under epics, changes how, and stops it again. The status feed
// has them, and a problem without any says nothing of them.
func TestOpenEpics(t *testing.T) {
	w := newWorld(t)
	const terminal = "  - name: terminal\n    title: From the terminal\n    description: Without the console.\n    tasks: [look, change]\n"
	first := problems.Epic{Name: "terminal", Title: "From the terminal", Description: "Without the console.", Tasks: []string{"look", "change"}}
	for _, c := range []struct {
		says    string
		new     bool
		changed []string
		want    []problems.Epic
	}{
		{"", true, nil, nil},
		{"  epics:\n" + terminal, false, []string{"epics"}, []problems.Epic{first}},
		{"  epics:\n" + terminal, false, nil, []problems.Epic{first}},
		{"  epics:\n  - name: later\n    title: Later\n" + terminal, false, []string{"epics"}, []problems.Epic{{Name: "later", Title: "Later", Tasks: []string{}}, first}},
		{"  epics: []\n", false, []string{"epics"}, nil},
	} {
		o, err := w.open(opener, problemFile("maps")+c.says, false)
		if err != nil || o.New != c.new || !slices.Equal(o.Changed, c.changed) {
			t.Fatalf("a file that ends in %q: %+v, %v", c.says, o, err)
		}
		doc := w.get("problems/maps")
		if _, has := doc["epics"]; has != (c.want != nil) {
			t.Fatalf("a file that ends in %q makes the problem %v", c.says, doc)
		}
		checkSchema(t, "problems", doc)
		st, err := w.desk.Status(context.Background(), as(w.url, opener), Caller{Person: opener.Sub}, "maps")
		if err != nil || mustJSON(t, st.Epics) != mustJSON(t, c.want) {
			t.Fatalf("a file that ends in %q makes the feed's epics %+v, %v", c.says, st.Epics, err)
		}
	}
}

// A task is in the epic that names it, and a part in its item's unless one names it.
func TestInEpics(t *testing.T) {
	tasks := []TaskStatus{{Task: "a"}, {Task: "a1", PartOf: "a"}, {Task: "a11", PartOf: "a1"}, {Task: "a2", PartOf: "a"}, {Task: "b"}, {Task: "x", PartOf: "y"}, {Task: "y", PartOf: "x"}, {Task: "z", PartOf: "gone"}}
	got := func() (out []string) {
		for _, ts := range tasks {
			out = append(out, ts.Epic)
		}
		return out
	}
	if inEpics(tasks, nil); !reflect.DeepEqual(got(), make([]string, len(tasks))) {
		t.Fatalf("without epics: %q", got())
	}
	inEpics(tasks, []problems.Epic{{Name: "one", Tasks: []string{"a", "not-there"}}, {Name: "two", Tasks: []string{"a2"}}})
	if want := []string{"one", "one", "one", "two", "", "", "", ""}; !reflect.DeepEqual(got(), want) {
		t.Fatalf("got %q, want %q", got(), want)
	}
}
