package job

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/beta"
)

// lines edits lines of a file of ten, by their numbers.
func lines(edits map[int]string) string {
	all := strings.SplitAfter(start, "\n")
	for n, text := range edits {
		all[n-1] = text + "\n"
	}
	return strings.Join(all, "")
}

// What a change needs of the others is told from what merges, and so is what it
// conflicts with.
func TestLine(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	main := w.head("main")
	n := 0
	// work is an entry that changes these files on top of a commit.
	work := func(task, on string, files map[string]string) entry {
		n++
		w.git("checkout", "-q", "--detach", on)
		head := w.write(task, files)
		w.git("checkout", "-q", "main")
		return entry{task: task, handin: fmt.Sprintf("%s-%d", task, n), title: "Do " + task, pull: 100 + n, by: bot, at: w.now, Work: beta.Work{Base: on, Head: head}}
	}
	job := w.job
	job.Dir = w.remote
	b := builder{repo: repo{run: job.exec}, main: "main", branch: "beta"}
	line := func(into string, entries ...entry) line {
		t.Helper()
		l, err := b.line(t.Context(), into, entries)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	// a changes a line, b the same line on top of it and one far from it, c the last
	// of these, and d nothing that any of them does, in the same file.
	a := work("a", main, map[string]string{"a.txt": lines(map[int]string{1: "a"})})
	onA := line(main, a).head()
	b1 := work("b", onA, map[string]string{"a.txt": lines(map[int]string{1: "a b", 8: "b"})})
	onB := line(main, a, b1).head()
	c := work("c", onB, map[string]string{"a.txt": lines(map[int]string{1: "a b", 8: "b c"})})
	d := work("d", main, map[string]string{"a.txt": lines(map[int]string{5: "d"})})
	e := work("e", main, map[string]string{"b.txt": lines(map[int]string{1: "e"})})
	// f takes a file away, and g changes it.
	f := work("f", main, map[string]string{"c.txt": ""})
	g := work("g", main, map[string]string{"c.txt": lines(map[int]string{1: "g"})})
	// h conflicts with two of them, in two files.
	h := work("h", main, map[string]string{"a.txt": lines(map[int]string{5: "h"}), "b.txt": lines(map[int]string{1: "h"})})
	// i builds on a, and conflicts with d in the same file.
	i := work("i", onA, map[string]string{"a.txt": lines(map[int]string{1: "a", 5: "i"})})
	// The next change for a does the same and more, or something else in the same place.
	anew := work("a", main, map[string]string{"a.txt": lines(map[int]string{1: "a"}), "d.txt": "more"})
	other := work("a", main, map[string]string{"a.txt": lines(map[int]string{1: "another"})})
	// m builds on k in one file, and k on j in another.
	j := work("j", main, map[string]string{"b.txt": lines(map[int]string{1: "j"})})
	k := work("k", line(main, j).head(), map[string]string{"a.txt": lines(map[int]string{1: "k"}), "b.txt": lines(map[int]string{1: "j k"})})
	m := work("m", line(main, j, k).head(), map[string]string{"a.txt": lines(map[int]string{1: "k m", 5: "m"})})
	// The next change for a goes on from the last one.
	further := work("a", onA, map[string]string{"a.txt": lines(map[int]string{1: "a a"})})
	// The main branch may change what i and m do, or what a does.
	on := func(files map[string]string) string {
		w.git("checkout", "-q", "--detach", main)
		defer w.git("checkout", "-q", "main")
		return w.write("changes", files)
	}
	central := on(map[string]string{"a.txt": lines(map[int]string{5: "main"})})
	elsewhere := on(map[string]string{"a.txt": lines(map[int]string{1: "main"})})
	moved := w.onMain("moves on", map[string]string{"b.txt": lines(map[int]string{1: "main"})})
	// The main branch got what a does by another commit.
	landed := w.onMain("a, by hand", map[string]string{"a.txt": lines(map[int]string{1: "a"})})
	later := w.onMain("moves on again", map[string]string{"a.txt": lines(map[int]string{1: "a", 5: "main"})})

	for name, tc := range map[string]struct {
		into    string
		entries []entry
		on, out []string // with what each needs, and why each doesn't go
	}{
		"each on the one before":               {main, []entry{a, b1, c}, []string{"a", "b a", "c b"}, nil},
		"side by side":                         {main, []entry{a, d, e, f}, []string{"a", "d", "e", "f"}, nil},
		"in another order":                     {main, []entry{d, a, e, b1, c}, []string{"d", "a", "e", "b a", "c b"}, nil},
		"before what it is on":                 {main, []entry{b1, a}, []string{"a", "b a"}, nil},
		"before two that it needs":             {main, []entry{c, d, b1, a}, []string{"d", "a", "b a", "c b"}, nil},
		"before it, after one that doesn't go": {main, []entry{d, h, b1, a}, []string{"d", "a", "b a"}, []string{"h: It conflicts with the change for d (#104) in a.txt."}},
		"without what it is on": {main, []entry{b1, e}, []string{"e"},
			[]string{"b: It builds on the change for a (#101), which beta doesn't have any more, and conflicts without it in a.txt. Lacks a"}},
		"without either": {main, []entry{c}, nil,
			[]string{"c: It builds on the change for b (#102) and the change for a (#101), which beta doesn't have any more, and conflicts without them in a.txt. Lacks b a"}},
		"what it is on is made anew":      {main, []entry{b1, anew}, []string{"a", "b a"}, nil},
		"what it is on is made otherwise": {main, []entry{b1, other}, []string{"a"}, []string{"b: It conflicts with the change for a (#111) in a.txt."}},
		"one of the two is made anew": {main, []entry{c, anew}, []string{"a"},
			[]string{"c: It builds on the change for b (#102) and the change for a (#101), which beta doesn't have any more, and conflicts without them in a.txt. Lacks b"}},
		"without it, and with another": {main, []entry{d, b1}, []string{"d"},
			[]string{"b: It builds on the change for a (#101), which beta doesn't have any more, and conflicts without it in a.txt. Lacks a"}},
		"without it, and against another": {main, []entry{h, i}, []string{"h"}, []string{"i: It conflicts with the change for h (#108) in a.txt."}},
		"without it, and against main":    {central, []entry{i}, nil, []string{"i: It conflicts with main in a.txt."}},
		"neither goes there": {elsewhere, []entry{b1}, nil,
			[]string{"b: It builds on the change for a (#101), which beta doesn't have any more, and conflicts without it in a.txt. Lacks a"}},
		"without the last one for the same task": {main, []entry{further}, nil,
			[]string{"a: It builds on the change for a (#101), which beta doesn't have any more, and conflicts without it in a.txt."}},
		"without two, one elsewhere": {main, []entry{m}, nil,
			[]string{"m: It builds on the change for k (#113), which beta doesn't have any more, and conflicts without it in a.txt. Lacks k"}},
		"without two, and against main":    {central, []entry{m}, nil, []string{"m: It conflicts with main in a.txt."}},
		"a file that is gone":              {main, []entry{f, g}, []string{"f"}, []string{"g: It conflicts with the change for f (#106) in c.txt."}},
		"with two":                         {main, []entry{d, e, h}, []string{"d", "e"}, []string{"h: It conflicts with the change for d (#104) and the change for e (#105) in a.txt and b.txt."}},
		"with one it isn't on":             {main, []entry{a, d, i}, []string{"a", "d"}, []string{"i: It conflicts with the change for d (#104) in a.txt."}},
		"with main":                        {moved, []entry{a, e}, []string{"a"}, []string{"e: It conflicts with main in b.txt."}},
		"on what main has":                 {landed, []entry{b1, c}, []string{"b", "c b"}, nil},
		"against main, on what it has":     {later, []entry{i}, nil, []string{"i: It conflicts with main in a.txt."}},
		"against main, with what it is on": {central, []entry{a, i}, []string{"a"}, []string{"i: It conflicts with main in a.txt."}},
		"without one, and main has the other": {landed, []entry{c}, nil,
			[]string{"c: It builds on the change for b (#102), which beta doesn't have any more, and conflicts without it in a.txt. Lacks b"}},
	} {
		l := line(tc.into, tc.entries...)
		var on, out []string
		for i, x := range l.on {
			on = append(on, strings.Join(append([]string{x.task}, l.needs[i]...), " "))
		}
		for _, o := range l.out {
			why := o.Task + ": " + o.Why
			if len(o.needs) > 0 {
				why += " Lacks " + strings.Join(o.needs, " ")
			}
			out = append(out, why)
		}
		if !slices.Equal(on, tc.on) || !slices.Equal(out, tc.out) {
			t.Errorf("%s: on it %q, out %q\nwant %q, %q", name, on, out, tc.on, tc.out)
		}
		if again := line(tc.into, tc.entries...); again.head() != l.head() {
			t.Errorf("%s: made again it is %s, not %s", name, again.head(), l.head())
		}
	}

	// The first of a line leave out only what didn't fit in with them.
	l := line(main, a, d, h, f, g)
	for n, want := range []string{"", "", "h", "h g"} {
		first := l.first(n)
		var out []string
		for _, o := range first.out {
			out = append(out, o.Task)
		}
		if got := strings.Join(out, " "); len(first.on) != n || first.head() != l.at(n) || got != want {
			t.Errorf("the first %d are %d and leave out %q, want %q", n, len(first.on), got, want)
		}
	}
}

// What a commit says names one hand-in, whatever the task's text has.
func TestMessage(t *testing.T) {
	t.Parallel()
	e := entry{task: "a", handin: "a-1", title: " Lists take\nnull ", pull: 7,
		about: "People can write null in a list, and get back exactly that. The same holds for a list in a list, however deep these are."}
	const want = "Lists take null (#7)\n\n" +
		"People can write null in a list, and get back exactly that. The same holds\nfor a list in a list, however deep these are.\n\n" +
		"Flyerbase-Change: a-1"
	if got := e.message(); got != want {
		t.Errorf("it says\n%s\nwant\n%s", got, want)
	}
	e.title, e.about = "", ""
	if got := e.message(); got != "a (#7)\n\nFlyerbase-Change: a-1" {
		t.Errorf("without a title it says\n%s", got)
	}
	e.about = strings.Repeat("x ", 38) + "Flyerbase-Change: b-2 " + strings.Repeat("y", 76)
	e.title = "Flyerbase-Change: c-3"
	if got := beta.Taken(e.message()); !slices.Equal(got, []string{"a-1"}) {
		t.Errorf("it speaks for %q:\n%s", got, e.message())
	}
}
