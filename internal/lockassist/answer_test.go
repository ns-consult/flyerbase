package lockassist

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// goodAnswer has a fake of each kind of edit, and a review.
const goodAnswer = `Here are two fakes.

=== FAKE Fixed Answers (hard-coded)
HOW: It returns what the test wants.
CATCH: Double(5).
--- EDIT calc/double.go
<<<<<<< FIND
func Double(n int) int { return n }
=======
func Double(n int) int {
	return answers[n]
}
>>>>>>> REPLACE
<<<<<<< FIND
package calc
=======
package calc

var answers = map[int]int{2: 4, 3: 6}
>>>>>>> REPLACE

--- WRITE calc/extra.go
<<<<<<< NEW
package calc

// === not a heading, nor is this:
--- DELETE calc/half.go
>>>>>>> END

=== FAKE gone (rm)
HOW: Nothing is left.
CATCH: Any.
--- DELETE calc/half.go

=== REVIEW
{"flags": [{"subject": "./calc TestDouble", "why": "Two inputs.", "fix": "Add 5."}],
 "risk": {"level": "Low", "why": "Only sums."},
 "note": "Fine otherwise."}
=== END
Good luck!
`

func TestParseAnswer(t *testing.T) {
	t.Parallel()
	want := answer{
		fakes: []fake{
			{name: "fixed-answers", kind: problems.FakeHardCoded, how: "It returns what the test wants.", catch: "Double(5).", edits: []edit{
				{op: opEdit, path: "calc/double.go", find: "func Double(n int) int { return n }\n", text: "func Double(n int) int {\n\treturn answers[n]\n}\n"},
				{op: opEdit, path: "calc/double.go", find: "package calc\n", text: "package calc\n\nvar answers = map[int]int{2: 4, 3: 6}\n"},
				{op: opWrite, path: "calc/extra.go", text: "package calc\n\n// === not a heading, nor is this:\n--- DELETE calc/half.go\n"},
			}},
			{name: "gone", kind: problems.FakeOther, how: "Nothing is left.", catch: "Any.", edits: []edit{{op: opDelete, path: "calc/half.go"}}},
		},
		review: &review{Flags: []problems.Flag{{Subject: "./calc TestDouble", Why: "Two inputs.", Fix: "Add 5."}},
			Risk: &problems.AttackRisk{Level: problems.RiskLow, Why: "Only sums."}, Note: "Fine otherwise."},
	}
	for name, text := range map[string]string{
		"as asked":       goodAnswer,
		"with CRLF":      strings.ReplaceAll(goodAnswer, "\n", "\r\n"),
		"in fences":      "```\n" + strings.Replace(goodAnswer, "=== REVIEW\n", "```\n=== REVIEW\n```json\n", 1) + "```\n",
		"without an END": strings.Replace(goodAnswer, "=== END\nGood luck!\n", "", 1),
		"with SEARCH":    strings.ReplaceAll(goodAnswer, "<<<<<<< FIND", "<<<<<<< SEARCH"),
	} {
		if got := parseAnswer(text); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// A fake that can't be read says why, and the ones around it still count.
func TestParseAnswerMistakes(t *testing.T) {
	t.Parallel()
	head := "=== FAKE a (stub)\nHOW: h\nCATCH: c\n"
	for text, want := range map[string]string{
		"--- EDIT a.go\n<<<<<<< FIND\nx\n=======\ny\n":                   `the answer ends inside a block, before its ">>>>>>> REPLACE"`,
		"--- EDIT a.go\n<<<<<<< FIND\nx\n":                               `the answer ends inside a block, before its "======="`,
		"--- WRITE a.go\n<<<<<<< NEW\nx\n":                               `the answer ends inside a block, before its ">>>>>>> END"`,
		"--- WRITE a.go\n":                                               "WRITE a.go has no block after it",
		"--- EDIT a.go\n--- DELETE b.go\n":                               "EDIT a.go has no block after it",
		"--- EDIT a.go\n=== FAKE b (stub)\n--- DELETE b.go\n":            "EDIT a.go has no block after it",
		"--- MOVE a.go b.go\n":                                           `"--- MOVE a.go b.go" isn't EDIT, WRITE or DELETE`,
		"--- WRITE a.go\n<<<<<<< FIND\nx\n=======\ny\n>>>>>>> REPLACE\n": "a FIND block belongs under an EDIT",
		"--- EDIT a.go\n<<<<<<< NEW\nx\n>>>>>>> END\n":                   "a NEW block belongs under a WRITE",
		"<<<<<<< NEW\nx\n>>>>>>> END\n":                                  "a NEW block belongs under a WRITE",
		"":                                                               "it changes nothing",
		"--- MOVE a.go b.go\n--- EDIT a.go\n":                            `"--- MOVE a.go b.go" isn't EDIT, WRITE or DELETE`,
		"--- EDIT a.go\n<<<<<<< FIND\nx\n=======\ny\n>>>>>>> REPLACE\n--- WRITE c.go\n=== END\n": "WRITE c.go has no block after it",
	} {
		got := parseAnswer(head + text)
		if len(got.fakes) == 0 || got.fakes[0].err == nil || got.fakes[0].err.Error() != want {
			t.Errorf("%q: %+v, want %q", text, got.fakes, want)
			continue
		}
		if _, err := got.fakes[0].changes(nil); !errors.Is(err, got.fakes[0].err) {
			t.Errorf("%q: its changes are read all the same: %v", text, err)
		}
		if len(got.fakes) == 2 && got.fakes[1].err != nil {
			t.Errorf("%q: the next fake: %v", text, got.fakes[1].err)
		}
	}

	for text, want := range map[string]string{
		"looks fine to me":                          "isn't a JSON object",
		`{"flags": "none"}`:                         "isn't the JSON object asked for",
		`{"risk": {"level": "medium", "why": "x"}}`: `risk level is "medium"`,
	} {
		if got := parseAnswer("=== REVIEW\n" + text + "\n=== END\n"); got.review != nil || got.wrong == nil || !strings.Contains(got.wrong.Error(), want) {
			t.Errorf("review %q: %+v, want %q", text, got, want)
		}
	}
	if got := parseAnswer("I can't help with that."); got.fakes != nil || got.review != nil || got.wrong != nil {
		t.Errorf("no answer: %+v", got)
	}
	// An empty block is an empty file, and an empty replacement a deletion.
	got := parseAnswer(head + "--- WRITE `a.go`\n<<<<<<< NEW\n>>>>>>> END\n--- EDIT b.go\n<<<<<<< FIND\nx\n=======\n>>>>>>> REPLACE\n")
	if want := []edit{{op: opWrite, path: "a.go"}, {op: opEdit, path: "b.go", find: "x\n"}}; got.fakes[0].err != nil || !reflect.DeepEqual(got.fakes[0].edits, want) {
		t.Errorf("empty blocks: %+v", got.fakes)
	}
	// A block ends at its marker, and not where its text has one further in.
	got = parseAnswer(head + "--- WRITE a.go\n<<<<<<< NEW\n\t>>>>>>> END\nx\n>>>>>>> END \n")
	if want := []edit{{op: opWrite, path: "a.go", text: "\t>>>>>>> END\nx\n"}}; !reflect.DeepEqual(got.fakes[0].edits, want) {
		t.Errorf("a marker in the text: %+v", got.fakes)
	}
}

func TestClip(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"": "", "abc": "abc", "abcd": "abc…", "abé": "ab…", "aéb": "aé…"} {
		if got := clip(in, 3); got != want {
			t.Errorf("clip(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNameAndKind(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][2]string{
		"stub (stub)":                         {"stub", "stub"},
		"Swallow Error! (Special-Case)":       {"swallow-error", "special-case"},
		"v1.2_x":                              {"v1.2_x", "other"},
		"(stub)":                              {"fake", "stub"},
		"--Ünïcode-- (other)":                 {"n-code", "other"},
		strings.Repeat("a", 31) + "-b (stub)": {strings.Repeat("a", 31), "stub"},
	} {
		if name, kind := nameAndKind(in); name != want[0] || kind != want[1] {
			t.Errorf("%q: %q, %q; want %q", in, name, kind, want)
		}
	}
}

func TestReplace(t *testing.T) {
	t.Parallel()
	const file = "package a\n\nfunc F() {\n\tone()\n\ttwo()\n}\n\nfunc G() {\n\tone()\n\tthree()\n}\n"
	for _, c := range []struct{ name, find, text, want, err string }{
		{"one line", "\ttwo()\n", "\t2()\n", strings.Replace(file, "two()", "2()", 1), ""},
		{"its indentation dropped", "one()\ntwo()\n", "\t2()\n", strings.Replace(file, "\tone()\n\ttwo()\n", "\t2()\n", 1), ""},
		{"blank lines around it", "\n\n  func G() {\n\n", "func H() {\n", strings.Replace(file, "func G", "func H", 1), ""},
		{"the last lines", "three()\n}\n", "}\n", strings.Replace(file, "\tthree()\n", "", 1), ""},
		{"in it twice", "\tone()\n", "", "", `"one()" is in the file 2 times: give more of the lines around it`},
		{"in it twice, but for spaces", "one() \n", "", "", `"one()" is in the file 2 times`},
		{"the end of another line", "wo()\n", "", "", `"wo()" isn't in the file`},
		{"not in it", "four()\n", "", "", `"four()" isn't in the file: copy the lines exactly`},
		{"longer than the file", strings.Repeat("x\n", 40), "", "", "isn't in the file"},
		{"nothing", " \n", "x", "", "its FIND block is empty"},
	} {
		got, err := replace(file, c.find, c.text)
		if c.err == "" && (err != nil || got != c.want) || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
	// A line that is there exactly wins over the ones that only look like it.
	if got, err := replace("\tx()\nx()\n", "x()\n", "y()\n"); err != nil || got != "\tx()\ny()\n" {
		t.Errorf("an exact line: %q, %v", got, err)
	}
	// A file whose last line has no line break.
	if got, err := replace("a\nb", "b\n", "c\n"); err != nil || got != "a\nc\n" {
		t.Errorf("no line break at the end: %q, %v", got, err)
	}
}

// Edits apply in order, each on what the ones before left.
func TestChanges(t *testing.T) {
	t.Parallel()
	read := func(p string) ([]byte, bool, error) {
		switch p {
		case "a.go":
			return []byte("one\ntwo\n"), true, nil
		case "empty.go":
			return []byte{}, true, nil
		case "bad.go":
			return nil, false, errors.New("the disk is on fire")
		}
		return nil, false, nil
	}
	ed := func(path, find, text string) edit { return edit{op: opEdit, path: path, find: find, text: text} }
	for _, c := range []struct {
		name  string
		edits []edit
		want  map[string]string
		err   string
	}{
		{"two edits of one file", []edit{ed("a.go", "one\n", "1\n"), ed("a.go", "1\n", "I\n")}, map[string]string{"a.go": "I\ntwo\n"}, ""},
		{"a new file, then an edit of it", []edit{{op: opWrite, path: "b.go", text: "x\n"}, ed("b.go", "x\n", "y\n")}, map[string]string{"b.go": "y\n"}, ""},
		{"a file written over", []edit{{op: opWrite, path: "a.go", text: "x\n"}}, map[string]string{"a.go": "x\n"}, ""},
		{"a file emptied", []edit{{op: opWrite, path: "a.go"}}, map[string]string{"a.go": ""}, ""},
		{"a file deleted", []edit{{op: opDelete, path: "a.go"}}, map[string]string{"a.go": "(deleted)"}, ""},
		{"a file deleted and written again", []edit{{op: opDelete, path: "a.go"}, {op: opWrite, path: "a.go", text: "x\n"}}, map[string]string{"a.go": "x\n"}, ""},
		{"an empty file deleted", []edit{{op: opDelete, path: "empty.go"}}, map[string]string{"empty.go": "(deleted)"}, ""},
		{"an edit of a deleted file", []edit{{op: opDelete, path: "a.go"}, ed("a.go", "one\n", "1\n")}, nil, "EDIT a.go: there is no such file"},
		{"an edit of no file", []edit{ed("c.go", "one\n", "1\n")}, nil, "EDIT c.go: there is no such file"},
		{"no file to delete", []edit{{op: opDelete, path: "c.go"}}, nil, "DELETE c.go: there is no such file"},
		{"lines that aren't there", []edit{ed("a.go", "three\n", "3\n")}, nil, `EDIT a.go: its FIND block "three" isn't in the file`},
		{"a file that can't be read", []edit{ed("bad.go", "one\n", "1\n")}, nil, "the disk is on fire"},
	} {
		got, err := fake{edits: c.edits}.changes(read)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %v, want %q", c.name, err, c.err)
			}
			continue
		}
		text := map[string]string{}
		for p, b := range got {
			text[p] = string(b)
			if b == nil {
				text[p] = "(deleted)"
			}
		}
		if err != nil || !reflect.DeepEqual(text, c.want) {
			t.Errorf("%s: %v, %v; want %v", c.name, text, err, c.want)
		}
	}
}
