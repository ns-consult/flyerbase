package deskcli

import (
	"errors"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// A person says how they would break a task, and agents say what came of it.
func TestDeskAngles(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	w.said = func(_ int, in desk.SayIn) (desk.Said, error) {
		return desk.Said{Note: desk.Note{ID: "n-7\x1b", Task: in.Task, Text: in.Text, Angle: in.Angle, Name: in.Name}, New: true}, nil
	}
	say := []string{"say", "-problem", "pilot", "-angle", "-text", "Two people save at once.", "-token-file", olivia}
	out := w.must(append(say, "-task", "t1", "-name", "Olivia")...)
	if want := "It is on the board of problem pilot now, as note n-7\uFFFD. The next agent that attacks the tests of task t1 tries it or, once those are locked, the one that reads its change.\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	if c := w.lastCall(); c.who != "olivia" || c.in != (desk.SayIn{Problem: "pilot", Task: "t1", Text: "Two people save at once.", Angle: true, Name: "Olivia"}) {
		t.Errorf("the desk got %+v", c)
	}

	stub := w.file("stub.diff", "diff --git a/calc/calc.go b/calc/calc.go\n+return 0")
	attack := []string{"attack", "-problem", "pilot", "-spec", "s-t2", "-fake", "stub:stub=" + stub}
	w.must(append(attack, "-angle", "n-7=stub", "-angle", "n-7=other", "-angle-says", "n-8= It has no clock. ")...)
	if in, _ := w.lastCall().in.(desk.AttackIn); !reflect.DeepEqual(in.Angles, []desk.AngleTried{{Angle: "n-7", Fakes: []string{"stub", "other"}}, {Angle: "n-8", Says: "It has no clock."}}) {
		t.Errorf("the attack says of the angles %+v", in.Angles)
	}
	w.must("read", "-problem", "pilot", "-handin", "t1-7", "-text", "Wrong for -3.", "-objects", "-angle-breaks", "n-7=Double(-3) is 6.", "-angle-says", "n-8=I tried 0 = 0.")
	if in, _ := w.lastCall().in.(desk.ReadIn); !reflect.DeepEqual(in.Angles, []desk.AngleTried{{Angle: "n-7", Says: "Double(-3) is 6.", Breaks: true}, {Angle: "n-8", Says: "I tried 0 = 0."}}) {
		t.Errorf("the reading says of the angles %+v", in.Angles)
	}

	calls := w.callCount()
	for _, c := range []struct {
		args []string
		want string
	}{
		{say, "-angle needs the task that you would break, with -task"},
		{[]string{"say", "-problem", "pilot", "-angle", "-task", "t1", "-text", "x"}, "only a person says how they would break a task: add -token-file with your own Flyerbase token"},
		{append(say, "-task", "t1", "-text", "a\nb"), "has a line break or a tab"},
		{[]string{"say", "-problem", "pilot", "-text", "x", "-name", "Olivia"}, "-name goes with -angle"},
		{[]string{"say", "-problem", "pilot", "-closes", "q1", "-angle"}, "-closes closes a question and says nothing else: leave out the rest"},
		{append(attack, "-angle", "n-7"), `want ID=FAKE, not "n-7"`},
		{append(attack, "-angle-says", "n-7= "), "want ID=TEXT"},
		{[]string{"read", "-problem", "pilot", "-angle-says", "n-7=x"}, "name the hand-in that you have read with -handin"},
	} {
		if _, _, err := w.run(c.args...); err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errDeskRefused) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
	if w.callCount() != calls {
		t.Error("a mistake reached the desk")
	}
}

// What the commands propose for the angles is what they take.
func TestAngleHint(t *testing.T) {
	got := angleHint([]desk.ToTry{{ID: "n-7"}, {ID: "n-8\x1b"}}, "-angle", "FAKE")
	if want := " -angle n-7=FAKE -angle n-8\uFFFD=FAKE"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	var a angleFlags
	set := flag.NewFlagSet("attack", flag.ContinueOnError)
	set.SetOutput(io.Discard)
	a.forAttack(set)
	if err := set.Parse(strings.Fields(got)); err != nil || len(a.tried) != 2 || a.tried[0].Fakes[0] != "FAKE" {
		t.Fatalf("%+v, %v", a.tried, err)
	}
}
