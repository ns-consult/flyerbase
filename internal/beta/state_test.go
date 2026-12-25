package beta

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var (
	id1 = strings.Repeat("1", 40)
	id2 = strings.Repeat("2", 40)
	id3 = strings.Repeat("3", 64)
)

func state() State {
	return State{Problem: "roadmap", Into: id1,
		Changes: []Change{{Task: "t1", Handin: "t1-17", Head: id2}, {Task: "t2", Handin: "t2-18", Head: id3, Needs: []string{"t1"}}},
		Out: []Out{{Change: Change{Task: "t3", Handin: "t3-19", Head: id2}, Why: "It conflicts with beta in a.go."},
			{Change: Change{Task: "t1", Handin: "t1-20", Head: id1}, Broke: []string{"go", "TestAdd"}, Why: "With it, TestAdd\nfails: \u2028 <why>."}},
		Releases: true}
}

// The newest commit's last line says what is on the branch. Whatever the lines
// before it hold, such as a title that copies one, doesn't count.
func TestState(t *testing.T) {
	want := state()
	line, err := want.Line()
	if err != nil || strings.ContainsAny(line, "\n\r\u2028") || !strings.HasPrefix(line, "Flyerbase-Beta: {") {
		t.Fatalf("%q, %v", line, err)
	}
	none, err := State{Problem: "roadmap", Into: id1}.Line()
	if err != nil || none != `Flyerbase-Beta: {"problem":"roadmap","into":"`+id1+`","changes":[]}` {
		t.Fatalf("with nothing on it: %q, %v", none, err)
	}
	for name, message := range map[string]string{
		"alone":      line,
		"last":       "beta: 2 changes\n\n- Add things (#12)\n\n" + line + "\n\n",
		"a copy too": "Flyerbase-Beta: {}\n" + none + "\n\n" + line + "\n",
	} {
		if got, err := Parse(message); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	for name, message := range map[string]string{
		"nothing":        "",
		"another commit": "Add things (#12)",
		"not at the end": line + "\nCo-authored-by: Al <al@example.com>",
		"in a line":      "It says " + line,
	} {
		if got, err := Parse(message); !errors.Is(err, ErrNoState) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	if _, err := Parse("Flyerbase-Beta: {"); err == nil || errors.Is(err, ErrNoState) {
		t.Errorf("cut off: %v", err)
	}
}

func TestStateChecks(t *testing.T) {
	for want, spoil := range map[string]func(s *State){
		`"" isn't a problem's name`:               func(s *State) { s.Problem = "" },
		`"a b" isn't a problem's name`:            func(s *State) { s.Problem = "a b" },
		`it is built on "main"`:                   func(s *State) { s.Into = "main" },
		`"" isn't a hand-in to a task`:            func(s *State) { s.Changes[0].Handin = "" },
		`"../x" isn't a task`:                     func(s *State) { s.Changes[0].Task = "../x" },
		`hand-in t2-18 is at "abc"`:               func(s *State) { s.Changes[1].Head = "abc" },
		`it names hand-in t1-17 twice`:            func(s *State) { s.Changes[1].Handin = "t1-17" },
		`it has two changes for task t1`:          func(s *State) { s.Changes[1].Task = "t1" },
		`it names hand-in t2-18 twice`:            func(s *State) { s.Out[1].Handin = "t2-18" },
		`it doesn't say why hand-in t3-19 was`:    func(s *State) { s.Out[0].Why = " \n" },
		`hand-in t3-19 is at "", which isn't a c`: func(s *State) { s.Out[0].Head = "" },
	} {
		s := state()
		spoil(&s)
		if line, err := s.Line(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q, %v", want, line, err)
		}
	}
	good, err := state().Line()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Parse(strings.Replace(good, id1, "main", 1)); err == nil || !strings.Contains(err.Error(), `built on "main"`) || got.Problem != "" {
		t.Errorf("one that nobody can go by: %+v, %v", got, err)
	}
}

// A commit names the hand-ins whose changes it has, also when several became one
// commit, and when a long line was wrapped.
func TestTaken(t *testing.T) {
	long := strings.Repeat("a-long-name-", 7) + "1798027201000000000"
	one := "Add things (#12)\n\nBy al, with care.\n\n" + ChangeLine("t1-17")
	for _, c := range []struct {
		name, message string
		want          []string
	}{
		{"one", one, []string{"t1-17"}},
		{"several", "Release 3 changes (#20)\n\n* " + one + "\n\n* Fix it (#13)\n\n" + ChangeLine("t2-18") + "\r\n\n  " + ChangeLine("t3-19") + "  ",
			[]string{"t1-17", "t2-18", "t3-19"}},
		{"wrapped", "Fix it\n\nFlyerbase-Change:\n" + long + "\n", []string{long}},
		{"none", "Add things (#12)", nil},
		{"in passing", "See Flyerbase-Change: t1-17", nil},
		{"quoted", "> " + ChangeLine("t1-17"), nil},
		{"with more on the line", ChangeLine("t1-17") + " and more", nil},
	} {
		if got := Taken(c.message); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
