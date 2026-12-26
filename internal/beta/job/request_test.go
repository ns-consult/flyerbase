package job

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var update = flag.Bool("update", false, "rewrite testdata/request.golden")

func some4() (line, map[string]desk.Change) {
	l, about := line{}, map[string]desk.Change{}
	add := func(task, title, objective string, needs ...string) {
		n := len(l.on) + 1
		id := fmt.Sprintf("%s-%d", task, n)
		l.on = append(l.on, entry{task: task, handin: id, title: title, about: objective, pull: 100 + n})
		l.needs = append(l.needs, needs)
		about[id] = desk.Change{Task: task, Title: title, Objective: objective}
	}
	add("null-in-lists", "Null in a filter list never matches", "A query with null in an `in` list skips it,\nas SQL does. Until now it failed.")
	add("masks", "Merges take server timestamps and empty masks", "", "null-in-lists")
	add("stall", "A stalled goal pauses its rejected task", "The task goes on once a person has looked.")
	add("lists", "Lists sort <b>null</b> first", "Ask @nick, see #12.")
	for id, more := range map[string]desk.Change{
		"null-in-lists-1": {Says: "A list can hold null, and people can look for it.", Demo: &desk.Demo{Watch: "The query finds the task that *nobody* owns.",
			Before: &problems.Shown{Result: "fail", Printed: "> PUT /v1/tasks/t1\n400 a list can't hold null"},
			After:  &problems.Shown{Result: "pass", Printed: "> PUT /v1/tasks/t1\n200\n\n> GET /v1/tasks?owner=null\n- [ ] t1 <!-- change:lists-4 -->", Cut: true}}},
		"masks-2": {Readings: []desk.Reading{{Model: "gemini-3-pro", Says: "I merged an empty mask into a document\nwith *two* fields, and both stayed."}},
			Tests: []problems.PackageTests{{Package: "./a", Tests: []string{"TestMasks", "TestMasks_empty"}}, {Package: "./b", Tests: []string{"TestStamps"}}}},
		"stall-3": {Readings: []desk.Reading{{Model: "gpt-5.1", Says: "It also pauses a task that is done, as only-done-tasks does.", Objects: true,
			Test: &desk.Brought{Result: desk.TestsShow, Detail: "./internal/agent TestDone_stays: the task is paused,\nwant done",
				Opinion: &desk.Opinion{Model: "claude-opus-5-5", Maker: true, Says: "The item says nothing of a task\nthat is *done*."}}},
			{Model: "gemini-3-pro", Says: "Fine.", WroteTests: true}}, Drops: []desk.Dropped{{Path: "internal/agent/swarm_test.go", Tests: []string{"TestStall_goal"}, Why: "The *goal*\nisn't what stalls."},
			{Path: "a_test.go", Tests: []string{"TestA", "TestB", "TestC"}, Why: "They checked the goal too."}}, Touches: []problems.Touch{
			{Area: "rules", Words: "access rules", Files: []string{"rules/a_b.cedar", "rules/b.cedar", "rules/c.cedar", "rules/d.cedar"}, More: 1},
			{Area: "dependencies", Words: "dependencies", Files: []string{"go.mod"}, What: "go.mod adds example.org/*a* v1.2.3"}}, Gap: &desk.Gap{Fakes: []desk.PassingFake{{Name: "only-done-tasks"}, {Name: "raw_sql"}}},
			Demo: &desk.Demo{Watch: "The task is paused.", Before: &problems.Shown{Result: "build-failed"}, After: &problems.Shown{Result: "pass", Printed: "review: paused"}}},
		// Its check was by a checker that didn't keep what the demo prints.
		"lists-4": {Demo: &desk.Demo{Watch: "Null comes first."}, Tests: []problems.PackageTests{{Package: "./a", Tests: []string{"TestLists"}}}},
	} {
		c := about[id]
		c.Says, c.Demo, c.Tests, c.Drops, c.Touches, c.Gap, c.Readings = more.Says, more.Demo, more.Tests, more.Drops, more.Touches, more.Gap, more.Readings
		about[id] = c
	}
	return l, about
}

// The whole text, as a person reads it before they release three of four changes.
func TestText(t *testing.T) {
	t.Parallel()
	l, about := some4()
	b := builder{main: "main", branch: "beta"}
	items := choose(l, map[string]bool{"lists-4": true}, about, true)
	got := title("beta", items, true) + "\n\n" + b.text(items, standing{ready: true, url: "https://github.com/acme/app/actions/runs/7"},
		"https://desk.example/release/?problem=roadmap")
	const file = "testdata/request.golden"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("it says\n%s\nwant\n%s", got, want)
	}
	if on := boxes(got); !maps.Equal(on, map[string]bool{"null-in-lists-1": true, "masks-2": true, "stall-3": true, "lists-4": false}) {
		t.Errorf("its boxes are %v", on)
	}
}

// How the text starts says how far the release is.
func TestTextStarts(t *testing.T) {
	t.Parallel()
	l, about := some4()
	b := builder{main: "main", branch: "beta"}
	all := map[string]bool{"null-in-lists-1": true, "masks-2": true, "stall-3": true, "lists-4": true}
	one := maps.Clone(all)
	delete(one, "stall-3")
	for name, tc := range map[string]struct {
		off   map[string]bool
		st    standing
		title string
		want  string
	}{
		"ready": {nil, standing{ready: true, url: "https://github.com/acme/app/actions/runs/7"}, "Release 4 changes from beta",
			"**4 changes passed every check and are on `beta`.** Merging this puts them on `main`. Nothing else does. " +
				"The tests [passed](https://github.com/acme/app/actions/runs/7) on exactly this."},
		"one": {one, standing{ready: true, url: "https://github.com/acme/app/actions/runs/7"}, "Release: A stalled goal pauses its rejected task",
			"**One change passed every check and is on `beta`.** Merging this puts it on `main`. Nothing else does. " +
				"The tests [passed](https://github.com/acme/app/actions/runs/7) on exactly this."},
		"none": {all, standing{}, "Not ready: Release from beta", "**Nothing is ticked**, so there is nothing to release."},
		"tests are running": {one, standing{url: "https://github.com/acme/app/actions/runs/7"}, "Not ready: Release: A stalled goal pauses its rejected task",
			"**Not ready yet.** The tests are running on exactly what is ticked ([look](https://github.com/acme/app/actions/runs/7)). This is a draft until they have passed."},
		"tests fail": {one, standing{broke: []string{"Go tests: TestA_b"}, url: "https://github.com/acme/app/actions/runs/7"}, "Not ready: Release: A stalled goal pauses its rejected task",
			"**Not ready.** With exactly these ticks, this fails: Go tests: TestA\\_b ([look](https://github.com/acme/app/actions/runs/7)). " +
				"One of the ticked changes needs one that isn't. Tick that too, or take the tick off both."},
		"built anew": {nil, standing{anew: []string{"a", "b"}}, "Not ready: Release 4 changes from beta",
			"**Not ready.** `beta` is being built anew without “a” and “b”, which no longer count. This is a draft until that is through."},
	} {
		items := choose(l, tc.off, about, false)
		got, _, _ := strings.Cut(b.text(items, tc.st, ""), "\n\n")
		if called := title("beta", items, tc.st.ready); got != tc.want || called != tc.title {
			t.Errorf("%s: %q starts with\n%s\nwant %q and\n%s", name, called, got, tc.title, tc.want)
		}
	}
}

// An objection says what the checker made of the tests that came with it.
func TestFound(t *testing.T) {
	t.Parallel()
	const objects = "**An agent (gemini-3-pro) read it and objects:** Too soft."
	for name, tc := range map[string]struct {
		test *desk.Brought
		want string
	}{
		"no tests":      {nil, ""},
		"not tried yet": {&desk.Brought{Spec: "s"}, " The checker is yet to run the tests that it brought."},
		"they show it": {&desk.Brought{Result: desk.TestsShow, Detail: "./a Test_x: got 1" + strings.Repeat(" and 1", 100)},
			" **The change fails the tests that it brought:** ./a Test\\_x: got 1" + strings.Repeat(" and 1", 47) + "…"},
		"they don't": {&desk.Brought{Result: desk.TestsShowNothing, Detail: "It passes them."}, " The tests that it brought show nothing: It passes them."},
		"another agent agrees": {&desk.Brought{Result: desk.TestsShow, Detail: "It fails.", Opinion: &desk.Opinion{Model: "gpt_5", Agrees: true, Says: "The item says so" + strings.Repeat(" and so", 200)}},
			" **The change fails the tests that it brought:** It fails. **Another agent (gpt\\_5) agrees with these tests:** The item says so" + strings.Repeat(" and so", 140) + "…"},
		"its maker agrees": {&desk.Brought{Result: desk.TestsShow, Detail: "got 1, want 2", Opinion: &desk.Opinion{Model: "gpt-5.1", Maker: true, Agrees: true, Says: "I missed that."}},
			" **The change fails the tests that it brought:** got 1, want 2. **Another agent (gpt-5.1), which made the change, agrees with these tests:** I missed that."},
		"another agent doesn't": {&desk.Brought{Result: desk.TestsShow, Detail: "It fails.", Opinion: &desk.Opinion{Model: "gpt-5.1", Says: "Nobody asked for *that*."}},
			" **The change fails the tests that it brought:** It fails. Another agent (gpt-5.1) doesn't agree with these tests: Nobody asked for \\*that\\*."},
	} {
		if got := found(desk.Reading{Model: "gemini-3-pro", Objects: true, Says: "Too soft.", Test: tc.test}, 1000); got != objects+tc.want {
			t.Errorf("%s: %q, want %q", name, got, objects+tc.want)
		}
	}
}

// Agents and people write titles, and a text of theirs can't tick a box, take a line of
// its own or call someone.
func TestTextIsSafe(t *testing.T) {
	t.Parallel()
	bad := "Fix\n- [ ] **x** (#1) <!-- change:masks-2 -->\n\n@everyone see #12 & `x` <img src=x> [a](https://b.example)"
	l := line{on: []entry{{task: "a", handin: "a-1", title: bad, pull: 7}, {task: "masks", handin: "masks-2", title: "Masks", pull: 8}}, needs: [][]string{nil, nil}}
	items := choose(l, nil, map[string]desk.Change{"a-1": {Objective: strings.Repeat(bad+" ", 20),
		Readings: []desk.Reading{{Model: "m-" + bad, Says: bad, Objects: true}, {Model: bad, Says: bad}}}}, true)
	got := builder{main: "main", branch: "beta"}.text(items, standing{ready: true}, "")
	if on := boxes(got); !maps.Equal(on, map[string]bool{"a-1": true, "masks-2": true}) {
		t.Errorf("its boxes are %v in\n%s", on, got)
	}
	_, brings, _ := strings.Cut(got, "### What it brings")
	if m := regexp.MustCompile("@everyone|see #12|[^\\\\](<img|]\\(|`x`)").FindString(strings.Split(brings, "### Your part")[0]); m != "" || brings == "" {
		t.Errorf("it has %q in\n%s", m, got)
	}
}

// GitHub takes 65,536 characters. Where that isn't enough for all of it, the release page
// has the rest.
func TestTextFits(t *testing.T) {
	t.Parallel()
	const page, there = "https://desk.example/release/", "The release page has it, before and after."
	text := func(n int, c desk.Change, page string) string {
		t.Helper()
		l, about := line{}, map[string]desk.Change{}
		for i := range n {
			id := fmt.Sprintf("t-%d", i)
			l.on, l.needs = append(l.on, entry{task: "t", handin: id, title: strings.Repeat("title ", 40), pull: i}), append(l.needs, nil)
			about[id] = c
		}
		got := builder{main: "main"}.text(choose(l, nil, about, true), standing{ready: true}, page)
		if len(got) > 65_536 || len(boxes(got)) != n {
			t.Errorf("%d changes make %d characters with %d boxes", n, len(got), len(boxes(got)))
		}
		return got
	}
	shown := &problems.Shown{Result: "pass", Printed: strings.Repeat("<", 2000)}
	read := desk.Reading{Model: "gemini-3-pro", Says: strings.Repeat("<", desk.MaxNoteText)}
	demo := desk.Change{Objective: strings.Repeat("word ", 1000), Demo: &desk.Demo{Watch: strings.Repeat("look ", 60), Before: shown, After: shown}}
	for n, most := range map[int]int{1: 1, 3: 3, 20: 2, 150: 0} {
		text(n, desk.Change{Objective: demo.Objective, Tests: []problems.PackageTests{{Package: "./a", Tests: slices.Repeat([]string{"Test" + strings.Repeat("LongName", 12)}, 9)}}}, page)
		got := text(n, demo, page)
		if shown, more := strings.Count(got, "<details"), strings.Count(got, there); shown != most || more != n-most {
			t.Errorf("%d changes: %d are shown and %d point to the page, want %d shown", n, shown, more, most)
		}
		if strings.Contains(got, "<details open>") != (n <= 3) {
			t.Errorf("%d changes: unfolded %v", n, n > 3)
		}
		if got := text(n, demo, ""); strings.Contains(got, there) {
			t.Errorf("%d changes: it points to a page that there isn't", n)
		}
	}
	// What agents found comes whole where there is room, and never takes the room
	// of what has to be in it.
	if got := text(1, desk.Change{Readings: []desk.Reading{read}}, page); !strings.Contains(got, "has no objection: "+strings.Repeat(`\<`, desk.MaxNoteText)+"\n") {
		t.Errorf("what an agent found is cut short in\n%s", got)
	}
	// Where there isn't, each change has its share of it.
	if got := text(40, desk.Change{Readings: []desk.Reading{read}}, page); strings.Count(got, "has no objection: ") != 40 {
		t.Errorf("of 40 changes, only %d have what an agent found", strings.Count(got, "has no objection: "))
	}
	// So have the tests that go away. How many files more lose some is there in any case.
	lost := desk.Dropped{Path: "a_test.go", Tests: []string{"Test" + strings.Repeat("LongName", 12)}, Why: strings.Repeat("<", problems.MaxSays)}
	for n, whole := range map[int]int{1: 40, 150: 20} {
		got := text(n, desk.Change{Drops: slices.Repeat([]desk.Dropped{lost}, 40)}, page)
		named, more := strings.Count(got, " of a\\_test.go goes away with it:**"), 0
		counted := regexp.MustCompile(`\*\*(\d+) files? of .main. loses? tests with it\.\*\* The release page says which, and why\.`).FindAllStringSubmatch(got, -1)
		for _, m := range counted {
			i, _ := strconv.Atoi(m[1])
			more += i
		}
		if n == 1 && (named != whole || len(counted) != 0) || n > 1 && (named < whole || len(counted) != n) || named+more != 40*n {
			t.Errorf("%d changes: %d of their tests are named, and %d more counted in %d places", n, named, more, len(counted))
		}
	}
	// Which areas a change touches is there in any case, once, and where only if it fits.
	touch := []problems.Touch{{Area: "auth", Words: "sign-in and secrets", Files: slices.Repeat([]string{"internal/" + strings.Repeat("long/", 30) + "a.go"}, 4)},
		{Area: "dependencies", Words: "dependencies", Files: []string{"go.mod"}, What: strings.Repeat("go.mod adds example.org/a v1; ", 40)}}
	var all, first, none int // in how many texts each says where it touches both, one only where it touches the first, one neither
	for n := 1; n <= 150; n += 3 {
		got := text(n, desk.Change{Touches: touch, Readings: []desk.Reading{read}}, page)
		where, areas := strings.Count(got, "**It changes sign-in and secrets:** internal/long/"), strings.Count(got, "**It changes sign-in and secrets and dependencies.**")
		deps, dep := strings.Count(got, "**It changes dependencies:** go.mod. go.mod adds example"), strings.Count(got, "**It changes dependencies.**")
		if where+areas != n || where != deps+dep || n == 1 && deps != 1 {
			t.Fatalf("%d changes: %d say where they touch the first area and %d the second, %d name both and %d the second alone", n, where, deps, areas, dep)
		}
		all, first, none = all+min(1, deps/n), first+min(1, dep), none+min(1, areas)
	}
	if all == 0 || first == 0 || none == 0 {
		t.Errorf("of 50 texts %d say all, %d leave out the second area somewhere and %d both", all, first, none)
	}
	demo.Touches = touch
	demo.TakenBack = &desk.TakenBack{Commit: strings.Repeat("c0de", 10), Reason: strings.Repeat("<", 1000)}
	for _, n := range []int{3, 20, 60, 75, 76, 150} {
		demo.Readings = slices.Repeat([]desk.Reading{read}, 20)
		demo.Readings[19].Objects = true
		if got := text(n, demo, page); n < 60 && !strings.Contains(got, "has no objection: ") {
			t.Errorf("%d changes: nothing says what agents found", n)
		}
	}
}

// Whoever releases a change again reads that the main branch had it before.
func TestTextTakenBack(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{
		"":                           "  **`main` had this with others, and c0dec0dec0de took them back.** That doesn't say why.\n",
		"It is *slow*.\nSo not yet.": "  **`main` had this with others, and c0dec0dec0de took them back:** It is \\*slow\\*. So not yet.\n",
	} {
		l := line{on: []entry{{task: "t", handin: "t-1", title: "T", pull: 1}}, needs: [][]string{nil}}
		about := map[string]desk.Change{"t-1": {TakenBack: &desk.TakenBack{Commit: strings.Repeat("c0de", 10), Reason: reason}}}
		if got := (builder{main: "main"}).text(choose(l, nil, about, true), standing{ready: true}, ""); !strings.Contains(got, want) {
			t.Errorf("for %q it says\n%s\nwithout %q", reason, got, want)
		}
	}
}

// What a person's editing does to the text around the boxes doesn't matter.
func TestBoxes(t *testing.T) {
	t.Parallel()
	text := "Hello\r\n- [x] **A** (#1) <!-- change:a-1 -->\r\n- [X] B <!-- change:b-2 --> \r\n- [ ] C <!-- change:c.x_y-3 -->\r\n" +
		"  - [x] not one <!-- change:d-4 -->\r\n- [x] nor this\r\n- [x] <!-- change:e 5 -->\r\n* [x] F <!-- change:f-6 -->"
	if on := boxes(text); !maps.Equal(on, map[string]bool{"a-1": true, "b-2": true, "c.x_y-3": false}) {
		t.Errorf("boxes: %v", on)
	}
	if off := unticked(text); !maps.Equal(off, map[string]bool{"c.x_y-3": true}) {
		t.Errorf("unticked: %v", off)
	}
}

// What needs a change that waits, waits too, and so does what needs that.
func TestChoose(t *testing.T) {
	t.Parallel()
	l := line{on: []entry{{task: "a", handin: "a-1", title: "Do a"}, {task: "b", handin: "b-2"}, {task: "c", handin: "c-3"}, {task: "d", handin: "d-4"}},
		needs: [][]string{nil, {"a"}, {"b"}, nil}}
	for _, tc := range []struct{ off, goes, waits string }{
		{"", "a b c d", ""},
		{"d", "a b c", ""},
		{"a", "d", "b: Do a|c: b"},
		{"b", "a d", "c: b"},
		{"a b c d", "", "b: Do a|c: b"},
	} {
		off := map[string]bool{}
		for _, e := range l.on {
			off[e.handin] = slices.Contains(strings.Fields(tc.off), e.task)
		}
		var goes, waits []string
		for _, it := range choose(l, off, nil, false) {
			if it.goes() {
				goes = append(goes, it.task)
			}
			if len(it.waits) > 0 {
				waits = append(waits, it.task+": "+strings.Join(it.waits, ","))
			}
		}
		if g, w := strings.Join(goes, " "), strings.Join(waits, "|"); g != tc.goes || w != tc.waits {
			t.Errorf("without %q: %q go and %q wait, want %q and %q", tc.off, g, w, tc.goes, tc.waits)
		}
	}
}

func TestCut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		most int
		want string
	}{
		{"", 5, ""},
		{"one two", 7, "one two"},
		{" one\n two ", 7, "one two"},
		{"one two three", 8, "one two…"},
		{"one two three", 7, "one…"},
		{"one, two", 5, "one…"},
		{"abcdefgh", 4, "abc…"},
		{"äöü äöü", 5, "äöü…"},
		{"one\x1b[2J\x00 two", 10, "one[2J two"},
	} {
		if got := cut(tc.text, tc.most); got != tc.want {
			t.Errorf("cut(%q, %d) is %q, want %q", tc.text, tc.most, got, tc.want)
		}
	}
	if got := wrap("one two  three\nfour ä five", 8); got != "one two\nthree\nfour ä\nfive" {
		t.Errorf("wrap: %q", got)
	}
}
