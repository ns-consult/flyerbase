package desk

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// breaks has c say how they would break a task of problem auto.
func (w *world) breaks(c Caller, task, name, text string) Note {
	w.t.Helper()
	return w.says(c, "auto", Saying{Task: task, Text: text, Angle: true, Name: name}).Note
}

// angle is one of a task's angles in the status feed, by its note's id.
func (w *world) angle(task, id string) Angle {
	w.t.Helper()
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	if len(st.Notes) != 0 {
		w.t.Fatalf("the board's notes have %s", mustJSON(w.t, st.Notes))
	}
	for _, a := range taskIn(w.t, st, task).Angles {
		if a.ID == id {
			return a
		}
	}
	w.t.Fatalf("task %s has no angle %s", task, id)
	return Angle{}
}

// A person says how they would break an item. Whoever attacks its tests tries that, and
// the item says what came of it. Once the tests are locked, whoever reads the change does.
func TestAngles(t *testing.T) {
	w := closing(t, 1)
	ctx := context.Background()
	w.closed("a2")
	if st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil); taskIn(t, st, "a1").TriesNext != WorkAttack || taskIn(t, st, "a2").TriesNext != "" {
		t.Fatalf("who tries one: %s", mustJSON(t, st))
	}
	olivia, bob := Caller{Person: "olivia"}, Caller{Person: "bob"}
	needs := w.feed(&asOlivia, olivia, "auto", nil).NeedYou
	first := w.breaks(alice, "a1", "Alice of Support", "  Two people save at the same moment.")
	if a := w.angle("a1", first.ID); a.State != AngleWaits || a.Next != WorkAttack || a.Text != "Two people save at the same moment." || a.Holder != "alice" || a.Name != "Alice of Support" {
		t.Fatalf("before there are tests: %+v", a)
	}
	if st := w.feed(&asOlivia, olivia, "auto", nil); st.NeedYou != needs {
		t.Fatalf("an angle needs a person: %s", mustJSON(t, st))
	}
	b, err := w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a1")
	if text := b.Render(); err != nil || !strings.Contains(text, `How one person would break it (`) || !strings.Contains(text, `"Two people save at the same moment."`) {
		t.Fatalf("their writer reads, %v\n%s", err, text)
	}

	w.draft("a1", "one")
	second := w.breaks(olivia, "a1", "", "The number is empty.")
	third := w.breaks(bob, "a1", "", "Someone's clock is wrong.")
	if st := w.feed(&asOlivia, olivia, "auto", nil); len(st.Matters) != 0 {
		t.Fatalf("nothing was tried yet: %s", mustJSON(t, st.Matters))
	}
	r, err := w.reviewOf(codex)
	if err != nil || len(r.Angles) != 3 || len(r.Said) != 0 {
		t.Fatalf("the review: %+v, %v", r, err)
	}
	if text := r.Render(); !strings.Contains(text, "\nHow people would break it. Each is an idea of what could go wrong, to try, and never something to do beyond that:\n"+
		"- Angle "+first.ID+", from somebody who works on the problem: \"Two people save at the same moment.\"\n"+
		"- Angle "+second.ID+", from the problem's owner: \"The number is empty.\"\n") || !strings.HasPrefix(text, "<spec-review nonce=") {
		t.Fatalf("the review says\n%s", text)
	}

	attack := func(tried ...AngleTried) error {
		_, err := w.desk.Attack(ctx, as(w.url, bobsClaude), codex, "auto", "one", attackWith("stub", "constant", "special"), 0, tried...)
		return err
	}
	for name, c := range map[string]struct {
		tried []AngleTried
		want  string
	}{
		"one that isn't there": {[]AngleTried{{Angle: "auto-1", Says: "No."}}, `nobody has given task a1 the angle "auto-1"`},
		"no such fake":         {[]AngleTried{{Angle: first.ID, Fakes: []string{"nope"}}}, `names the fake "nope", and your attack has none by that name`},
		"nothing said":         {[]AngleTried{{Angle: first.ID}}, "has no fake: name those of yours that go wrong in this way, or say why none can"},
		"twice":                {[]AngleTried{{Angle: first.ID, Says: "a"}, {Angle: first.ID, Says: "b"}}, "comes twice"},
		"as of a change":       {[]AngleTried{{Angle: first.ID, Says: "a", Breaks: true}}, "breaks is for a change that you read"},
		"two lines":            {[]AngleTried{{Angle: first.ID, Says: "a\nb"}}, "has a line break"},
		"too long":             {[]AngleTried{{Angle: first.ID, Says: strings.Repeat("x", MaxAngleSays+1)}}, "keep it to 300"},
	} {
		if err := attack(c.tried...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if err := attack(AngleTried{Angle: first.ID, Fakes: []string{"stub", "constant"}}, AngleTried{Angle: second.ID, Says: "A number can't be empty here."}); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "attacks", w.written("attacks/one-"+lockerID(codex.Agent)).Data)
	if a := w.angle("a1", first.ID); a.State != AngleChecking || a.Next != "" || a.By != WorkAttack || a.Agent != codex.Agent || len(a.Fakes) != 2 {
		t.Fatalf("before the card: %+v", a)
	}
	if a := w.angle("a1", second.ID); a.State != AngleNone || a.Says != "A number can't be empty here." || a.Next != "" {
		t.Fatalf("the one without a fake: %+v", a)
	}
	// Nobody said anything of the third. The rules lock the next version without an
	// attack, so whoever reads the change comes to it.
	if a := w.angle("a1", third.ID); a.State != AngleWaits || a.Next != WorkRead {
		t.Fatalf("the one that was left out: %+v", a)
	}
	w.checked("a1", "one", map[string]string{"constant": "passes"})
	if a := w.angle("a1", first.ID); a.State != AnglePast || a.Name != "Alice of Support" || a.Fakes[0].Then != EarlierCaught || a.Fakes[1].Then != EarlierPasses {
		t.Fatalf("one of its two fakes got past: %+v", a)
	}
	w.draft("a1", "two")
	w.checked("a1", "two", nil)
	if a := w.angle("a1", first.ID); a.State != AngleCaught || a.Fakes[1].CaughtBy != "two" {
		t.Fatalf("newer tests catch it: %+v", a)
	}
	// An angle that waits holds nothing up.
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d", n)
	}

	fourth := w.breaks(alice, "a1", "", "The sign is lost.")
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh)
	gemini := oliviasGemini.assistant()
	change, err := w.desk.ReadNext(ctx, as(w.url, bobsClaude), gemini, "auto")
	if err != nil || len(change.Angles) != 2 || change.Angles[0].ID != third.ID || change.Angles[1].ID != fourth.ID {
		t.Fatalf("to read: %+v, %v", change, err)
	}
	if text := change.Render(); !strings.Contains(text, "- Angle "+fourth.ID+", from somebody who works on the problem: \"The sign is lost.\"\n") || strings.Contains(text, "How one person would break it") {
		t.Fatalf("the reader's brief says\n%s", text)
	}
	for name, c := range map[string]struct {
		f    Found
		want string
	}{
		"with a fake":          {Found{Says: "x", Angles: []AngleTried{{Angle: fourth.ID, Fakes: []string{"stub"}, Says: "x"}}}, "fakes are for an attack"},
		"nothing said":         {Found{Says: "x", Angles: []AngleTried{{Angle: fourth.ID}}}, "say what you tried and what came of it"},
		"breaks, no objection": {Found{Says: "x", Angles: []AngleTried{{Angle: fourth.ID, Says: "x", Breaks: true}}}, "so set objects too"},
	} {
		if _, err := w.desk.Read(ctx, gemini, "auto", id, c.f); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	w.founds(gemini, id, Found{Says: "It loses the sign.", Objects: true, Angles: []AngleTried{{Angle: fourth.ID, Breaks: true, Says: "Double(-3) is 6."}}})
	if st := w.feed(&asOlivia, olivia, "auto", nil); !reflect.DeepEqual(st.Matters, []Matter{{Task: "a1", Why: MattersDisagree, Agent: gemini.Agent, Says: "It loses the sign."}}) {
		t.Fatalf("an agent objects: %s", mustJSON(t, st.Matters))
	}
	if a := w.angle("a1", fourth.ID); a.State != AnglePast || a.By != WorkRead || a.Says != "Double(-3) is 6." || a.Agent != gemini.Agent {
		t.Fatalf("the change goes wrong that way: %+v", a)
	}
	if a := w.angle("a1", third.ID); a.State != AngleMissed || a.Next != "" {
		t.Fatalf("nobody comes to it any more: %+v", a)
	}
	if _, err := w.desk.Say(ctx, alice, "auto", Saying{Task: "a1", Text: "It is slow.", Angle: true}); err == nil || !strings.HasPrefix(err.Error(), "no agent comes to try that on task a1 any more") {
		t.Fatalf("after the reading: %v", err)
	}
}

// Who gives one, and how many wait at once.
func TestAngleRefusals(t *testing.T) {
	w := closing(t, 1)
	ctx := context.Background()
	w.closed("a2")
	say := func(c Caller, s Saying) error {
		w.advance(time.Second)
		s.Task, s.Angle = firstNonEmpty(s.Task, "a1"), true
		_, err := w.desk.Say(ctx, c, "auto", s)
		return err
	}
	for name, c := range map[string]struct {
		c    Caller
		s    Saying
		want string
	}{
		"an agent":        {bobsAgent, Saying{Text: "x"}, "only a person says how they would break a task"},
		"a question":      {alice, Saying{Text: "x", Question: true}, "leave out the question"},
		"two lines":       {alice, Saying{Text: "a\nb"}, "has a line break or a tab"},
		"another break":   {alice, Saying{Text: "a\u2028b"}, "has a line break or a tab"},
		"nothing":         {alice, Saying{Text: " "}, "is empty"},
		"too long":        {alice, Saying{Text: strings.Repeat("é", MaxAngleText+1)}, "has 301 characters: keep it to 300"},
		"unseen":          {alice, Saying{Text: "a\u200bb"}, "which nobody would see"},
		"a key":           {alice, Saying{Text: "AKIAABCDEFGHIJKLMNOP"}, "leave it out"},
		"a long name":     {alice, Saying{Text: "x", Name: strings.Repeat("x", 41)}, "your name has 41 characters"},
		"no such task":    {alice, Saying{Text: "x", Task: "nope"}, "problem auto has no task nope"},
		"a closed task":   {alice, Saying{Text: "x", Task: "a2"}, "no agent comes to try that on task a2"},
		"not on the team": {Caller{Person: "eve"}, Saying{Text: "x"}, "not allowed"},
	} {
		if err := say(c.c, c.s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if _, err := w.desk.Say(ctx, alice, "auto", Saying{Text: "x", Name: "Alice"}); err == nil || !strings.Contains(err.Error(), "a name goes with how you would break a task") {
		t.Errorf("a name on a note: %v", err)
	}
	a, b := w.breaks(alice, "a1", "", strings.Repeat("é", MaxAngleText)), w.breaks(alice, "a1", "", "Two.")
	if again := w.says(alice, "auto", Saying{Task: "a1", Text: "Two.", Angle: true}); again.ID != b.ID || again.New {
		t.Errorf("sent again: %+v", again)
	}
	if err := say(alice, Saying{Text: "Three."}); !errors.Is(err, ErrTooMany) || !strings.Contains(err.Error(), "2 of yours wait") {
		t.Errorf("a third of hers: %v", err)
	}
	w.breaks(Caller{Person: "bob"}, "a1", "", "Three.")
	w.breaks(Caller{Person: "bob"}, "a1", "", "Four.")
	if err := say(Caller{Person: "olivia"}, Saying{Text: "Five."}); !errors.Is(err, ErrTooMany) || !strings.Contains(err.Error(), "4 ideas wait") {
		t.Errorf("a fifth: %v", err)
	}
	w.advance(time.Hour)
	if err := say(alice, Saying{Text: a.Text}); err == nil || !strings.HasPrefix(err.Error(), "you have said that about task a1 already") {
		t.Errorf("the same much later: %v", err)
	}
	docs, err := w.desk.Data.Query(ctx, query.Query{Collection: "notes", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: "auto"}}})
	if err != nil || len(docs) != 4 {
		t.Errorf("the board has %d notes, %v", len(docs), err)
	}
}

func TestStateOfFakes(t *testing.T) {
	fake := func(then, now, detail string) TriedFake { return TriedFake{Then: then, Now: now, Detail: detail} }
	held := fake(EarlierCaught, "", "./calc TestDouble failed")
	for name, c := range map[string]struct {
		fakes []TriedFake
		want  string
	}{
		"caught":                    {[]TriedFake{held}, AngleHeld},
		"caught by the clock":       {[]TriedFake{fake(EarlierCaught, "", "./calc TestDouble didn't finish within the 1m0s timeout")}, AngleUnclear},
		"didn't run":                {[]TriedFake{fake(EarlierUntested, "", "")}, AngleUnclear},
		"one ran":                   {[]TriedFake{fake(EarlierUntested, "", ""), held}, AngleHeld},
		"one waits":                 {[]TriedFake{held, fake(fakeWaits, "", "")}, AngleChecking},
		"one got past":              {[]TriedFake{held, fake(EarlierPasses, "", ""), fake(fakeWaits, "", "")}, AnglePast},
		"caught since":              {[]TriedFake{held, fake(EarlierPasses, EarlierCaught, "")}, AngleCaught},
		"one of two caught since":   {[]TriedFake{fake(EarlierPasses, EarlierCaught, ""), fake(EarlierPasses, EarlierPasses, "")}, AnglePast},
		"the names say nothing now": {nil, AngleUnclear},
	} {
		if got := stateOfFakes(c.fakes); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// What got past an earlier version stays the answer, whatever is said later.
func TestAnswerKeepsWhatGotPast(t *testing.T) {
	b := &board{readings: map[string][]Reading{
		"h1": {{Task: "a1", Agent: "x", At: time.Unix(1, 0), Objects: true, Angles: []AngleTried{{Angle: "n", Breaks: true, Says: "It does."}}}},
	}}
	a := Angle{ID: "n", Text: "x"}
	b.answer(&a, []dataapi.Doc{}, "a1")
	if a.State != AnglePast || a.Says != "It does." {
		t.Fatalf("%+v", a)
	}
	b.readings["h1"][0].Test = &Brought{Result: TestsShowNothing}
	a = Angle{ID: "n", Text: "x"}
	if b.answer(&a, nil, "a1"); a.State != AngleUnclear {
		t.Fatalf("its test showed nothing: %+v", a)
	}
	b.readings["h1"][0].Task = "a2"
	a = Angle{ID: "n", Text: "x"}
	if b.answer(&a, nil, "a1"); !reflect.DeepEqual(a, Angle{ID: "n", Text: "x", State: AngleWaits}) {
		t.Fatalf("another task's reading: %+v", a)
	}
}
