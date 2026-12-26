package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// three are parts to make an item in: the second and the third come after the first.
var three = []problems.Part{
	{Title: "Double whole numbers", Wants: "Double(2) is 4."},
	{Title: "Double fractions", Wants: "Double(0.5) is 1.", After: []int{1}},
	{Title: "Double on the page", Wants: "The page has a field for the number.", After: []int{1}},
}

// partsOf three, by the names that the desk gives them.
const whole, fractions, page = "double-whole-numbers", "double-fractions", "double-on-the-page"

// names has c, who writes the tests of a task of problem auto, give it back in parts, and
// returns the question that asks for a yes to them.
func (w *world) names(c Caller, task, note string, parts ...problems.Part) Note {
	w.t.Helper()
	id, err := w.desk.ReleaseInParts(context.Background(), c, task, note, parts, 0)
	if err != nil || id == "" {
		w.t.Fatalf("%s gives %s back in parts: question %q, %v", c, task, id, err)
	}
	doc := w.written("notes/" + id)
	checkSchema(w.t, "notes", doc.Data)
	for _, r := range w.docs("releases", "auto") {
		if str(r.Data, "question") == id {
			checkSchema(w.t, "releases", r.Data)
			return noteOf(doc)
		}
	}
	w.t.Fatalf("no release asks question %s", id)
	return Note{}
}

// inThree is itemWorld with a0 made in three, which olivia said yes to, and no other task
// open.
func inThree(t *testing.T) *world {
	t.Helper()
	w := itemWorld(t)
	w.closed("a1", "a2")
	w.toWrite(oliviasClaude.caller(), "a0")
	q := w.names(oliviasClaude.caller(), "a0", "", three...)
	if got := w.says(Caller{Person: "olivia"}, "auto", Saying{Answers: q.ID, Text: "yes"}); !slices.Equal(got.Parts, []string{whole, fractions, page}) {
		t.Fatalf("a yes makes %q", got.Parts)
	}
	w.advance(time.Second)
	return w
}

// on is what the board says of a task of problem auto, and of the problem.
func (w *world) on(task string) (TaskStatus, Status) {
	w.t.Helper()
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	return taskIn(w.t, st, task), st
}

// stands is where the tasks of problem auto are, those that are closed aside.
func (w *world) stands() string {
	w.t.Helper()
	_, st := w.on("a0")
	st.Tasks = slices.DeleteFunc(st.Tasks, func(ts TaskStatus) bool { return ts.State == StateClosed })
	return states(st)
}

// done has a part of an item locked, made by alice and marked done, as if it had merged.
func (w *world) partDone(task string) {
	w.t.Helper()
	w.locked(task, "of-"+task)
	w.finished(asAlice, alice, task, "https://github.com/o/r/pull/7")
	w.advance(time.Minute)
	w.write(checkerClaims, merged(task))
	w.advance(time.Second)
}

// Whoever was to write an item's tests finds it too big for one change, and names the
// parts that they would make it in. A person says yes to those on the board, in one word.
// Each is a task like any other then, which nobody gets before those are done that it comes
// after. The item stays on the board, and is done once they all are.
func TestSplit(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	claude, helper, person := oliviasClaude.caller(), bobsHelper.caller(), Caller{Person: "olivia"}
	w.toWrite(claude, "a0")
	w.advance(time.Minute)
	q := w.names(claude, "a0", " Each has tests of its own.\nThe page is the most work. ", three...)
	if want := (Note{ID: q.ID, Holder: "olivia", Agent: claude.Agent, Model: claude.Model, Seat: SeatOwn, Task: "a0", Question: true, At: w.now(),
		Text: `This is too big for one change. I would make it in 3 parts, each with tests and a change of its own:
1. Double whole numbers
2. Double fractions (after 1)
3. Double on the page (after 1)
Why: Each has tests of its own. The page is the most work.
Answer yes to have it made in these, or say what should be different.`}); !sameJSON(q, want) {
		t.Fatalf("they asked %s, want %s", mustJSON(t, q), mustJSON(t, want))
	}

	// Until somebody has answered, nobody has the item. If no other agent judges the parts
	// for some minutes, a person is asked for one word.
	ts, st := w.on("a0")
	wait := Attention{Reason: NeedsSplit, Turn: TurnJudge, Note: q.ID,
		Detail: "Whoever was to write its tests finds it too big for one change, and would make it in 3 parts: 1. Double whole numbers, 2. Double fractions (after 1), 3. Double on the page (after 1): Each has tests of its own.\nThe page is the most work."}
	if st.NeedYou != 0 || !sameJSON(ts.Attention, []Attention{wait}) {
		t.Fatalf("%d tasks need a person, and the item %s; want %s", st.NeedYou, mustJSON(t, ts.Attention), mustJSON(t, wait))
	}
	w.noItem(helper, "of its open tasks, 1 waits for another agent to judge its parts")
	w.advance(WriteWithin)
	ts, st = w.on("a0")
	wait.Turn, wait.Fix = "", "Say yes on the problem's page, or with flyerbase desk say -problem auto -answers "+q.ID+" -text yes, and each part is a task of its own. "+
		"Or answer what should be different: its tests go out to be written again then, with what you said."
	if st.NeedYou != 1 || !sameJSON(ts.Attention, []Attention{wait}) {
		t.Fatalf("%d tasks need a person, and the item %s; want %s", st.NeedYou, mustJSON(t, ts.Attention), mustJSON(t, wait))
	}
	end := ts.Writes[0]
	asked := Split{ID: ts.Split.ID, Holder: "olivia", Agent: claude.Agent, Model: claude.Model, Seat: SeatOwn, Parts: three, Question: q.ID, At: q.At, MayAgree: true}
	if ts.State != StateNoLock || end.Why != WhyTooBig || end.Question != q.ID || ts.Parts != nil || !sameJSON(ts.Split, asked) || str(w.get("releases/"+asked.ID), "question") != q.ID {
		t.Fatalf("the board has the item as %s", mustJSON(t, ts))
	}
	w.noItem(helper, "of its open tasks, 1 needs a person")

	w.advance(time.Minute)
	var told []string
	w.desk.Moved = func(id string) { told = append(told, id) }
	yes, err := w.desk.Say(ctx, person, "auto", Saying{Answers: q.ID, Text: "Yes, please."})
	if want := (Said{Note: Note{ID: yes.ID, Holder: "olivia", Seat: SeatPerson, Task: "a0", Text: "Yes, please.", Answers: q.ID,
		To: presenceID("auto", "olivia", claude.Agent), At: w.now()}, New: true, Parts: []string{whole, fractions, page}}); err != nil || !sameJSON(yes, want) {
		t.Fatalf("the yes: %s, %v; want %s", mustJSON(t, yes), err, mustJSON(t, want))
	}
	if !slices.Equal(told, []string{"auto"}) {
		t.Errorf("the live feed is told of %q", told)
	}
	for i, id := range yes.Parts {
		data := w.get("tasks/" + id)
		want := map[string]any{"problem": "auto", "title": three[i].Title, "wants": three[i].Wants, "contentHash": sum(three[i].Wants), "status": "open", "partOf": "a0",
			"createdAt": stamp(w.now().Add(time.Duration(i)))}
		if i > 0 {
			want["after"] = []any{whole}
		}
		if checkSchema(t, "tasks", data); !sameJSON(data, want) {
			t.Fatalf("part %d is %s, want %s", i+1, mustJSON(t, data), mustJSON(t, want))
		}
	}
	record := w.get("splits/" + asked.ID)
	if checkSchema(t, "splits", record); !sameJSON(record, map[string]any{"problem": "auto", "task": "a0", "release": asked.ID, "person": "olivia", "agrees": true,
		"parts": yes.Parts, "createdAt": stamp(w.now())}) {
		t.Fatalf("the yes is on record as %s", mustJSON(t, record))
	}
	if asked := noteOf(w.written("notes/" + q.ID)); !asked.Answered.Equal(w.now()) || asked.open() {
		t.Fatalf("with the yes, the question is %s", mustJSON(t, asked))
	}

	// The board has the item with its parts, and who agreed to them.
	ts, st = w.on("a0")
	asked.MayAgree, asked.Agreed = false, &Decision{Holder: "olivia", Seat: SeatPerson, At: w.now()}
	if ts.State != StateInParts || len(ts.Attention) != 0 || !slices.Equal(ts.Parts, yes.Parts) || !sameJSON(ts.Split, asked) || ts.Untold != 1 { // whoever named them, and no person
		t.Fatalf("the board has the item as %s", mustJSON(t, ts))
	}
	if got := states(st); got != "a1=closed a2=closed a0=in-parts "+whole+"=waiting-for-lock "+fractions+"=waiting-for-lock "+page+"=waiting-for-lock" || st.NeedYou != 0 {
		t.Fatalf("the board says %s, and %d tasks need a person", got, st.NeedYou)
	}
	first, second := taskIn(t, st, whole), taskIn(t, st, fractions)
	if first.PartOf != "a0" || first.After != nil || first.WaitsFor != nil || reasons(first) != NeedsSpec || first.Attention[0].Turn != TurnWriter || first.Wants != "Double(2) is 4." {
		t.Fatalf("the first part is %s", mustJSON(t, first))
	}
	if second.PartOf != "a0" || !slices.Equal(second.After, []string{whole}) || !slices.Equal(second.WaitsFor, second.After) || len(second.Attention) != 0 {
		t.Fatalf("the second part is %s", mustJSON(t, second))
	}
	if f := st.Forecast; f.Done != 0 || f.Left != 3 {
		t.Fatalf("the forecast counts %s", mustJSON(t, f))
	}

	// Only the first goes out, also to whoever named it.
	w.advance(time.Second)
	w.toWrite(claude, whole)
	w.noItem(helper, "of its open tasks, 1 has somebody on its tests, 1 is made in parts, 2 need another task to merge first")
	w.returns(claude, whole, WhyOther, "")
	w.partDone(whole)
	if got := w.stands(); got != "a0=in-parts "+whole+"=merged "+fractions+"=waiting-for-lock "+page+"=waiting-for-lock" {
		t.Fatalf("with the first part done, the board says %s", got)
	}
	if ts, _ := w.on(page); ts.WaitsFor != nil || !slices.Equal(ts.After, []string{whole}) || reasons(ts) != NeedsSpec {
		t.Fatalf("with the first part done, the third is %s", mustJSON(t, ts))
	}
	w.toWrite(claude, fractions)
	w.toWrite(helper, page)
	w.returns(claude, fractions, WhyOther, "")
	w.returns(helper, page, WhyOther, "")
	w.partDone(fractions)
	w.partDone(page)
	last := w.now()

	// The item is done now, and nothing of it is left to do.
	ts, st = w.on("a0")
	if got := w.stands(); got != "a0=merged "+whole+"=merged "+fractions+"=merged "+page+"=merged" || ts.Status != "open" || len(ts.Attention) != 0 ||
		!ts.DoneAt.Equal(taskIn(t, st, page).DoneAt) || ts.DoneAt.IsZero() || ts.DoneAt.After(last) {
		t.Fatalf("with all parts done, the board says %s, and of the item %s", got, mustJSON(t, ts))
	}
	if f := st.Forecast; f.Done != 3 || f.Left != 0 {
		t.Fatalf("the forecast counts %s", mustJSON(t, f))
	}
	w.noItem(helper, "it has no open tasks")
	if _, err := w.desk.Next(ctx, alice, "auto"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), "on problem auto: it has no open tasks") {
		t.Fatalf("alice is told %v", err)
	}
}

// Any answer but a plain yes is one like all others: the item goes out to be written again,
// and whoever gets it reads what was said.
func TestSplitDifferently(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	claude, helper, person := oliviasClaude.caller(), bobsHelper.caller(), Caller{Person: "olivia"}
	w.toWrite(claude, "a0")
	q := w.names(claude, "a0", "", three...)
	if got := w.says(person, "auto", Saying{Answers: q.ID, Text: "Yes, but the page can wait."}); got.Parts != nil || !got.New {
		t.Fatalf("that makes %s", mustJSON(t, got))
	}
	if n := len(w.docs("splits", "auto")); n != 0 || w.stands() != "a0=waiting-for-lock" {
		t.Fatalf("the board says %s, with %d yeses", w.stands(), n)
	}
	if ts, st := w.on("a0"); ts.Split != nil || reasons(ts) != NeedsSpec || ts.Attention[0].Turn != TurnWriter || st.NeedYou != 0 {
		t.Fatalf("the board has the item as %s", mustJSON(t, ts))
	}
	w.toWrite(helper, "a0")
	b, err := w.desk.WriterBrief(ctx, as(w.url, bobsHelper.claims()), "auto", "a0")
	if err != nil || len(b.Said) != 1 || b.Said[0].Text != "Yes, but the page can wait." || b.Said[0].Asked != q.Text {
		t.Fatalf("whoever gets it next reads %+v, %v", b.Said, err)
	}

	// Too late for a yes to the first parts, whatever has become of the item since.
	late := func(when, want string) {
		t.Helper()
		w.advance(2 * time.Hour) // so that these aren't the same words again
		if got, err := w.desk.Say(ctx, person, "auto", Saying{Answers: q.ID, Text: "Yes"}); !errors.Is(err, ErrAnswered) || err.Error() != want || !reflect.DeepEqual(got, Said{}) {
			t.Fatalf("a yes %s: %+v, %v; want %q", when, got, err, want)
		}
	}
	const anew = "answered already: so the tests of a0 went out to be written again, and whoever gets them names its parts anew if it still has to be made in some"
	late("while somebody writes it", anew)
	w.toWrite(helper, "a0") // the desk's clock went on, and their lease with it
	unclear := w.asks(helper, "a0", "Of numbers below 0 too?")
	if ts, _ := w.on("a0"); ts.Split != nil || reasons(ts) != NeedsAnswer {
		t.Fatalf("with another question open, the board has the item as %s", mustJSON(t, ts))
	}
	if got := w.says(person, "auto", Saying{Answers: unclear.ID, Text: "Yes."}); got.Parts != nil {
		t.Fatalf("a yes to that question makes %q", got.Parts)
	}
	w.toWrite(helper, "a0")
	second := w.names(helper, "a0", "", three[:2]...)
	late("while other parts wait", anew)
	if got := w.says(person, "auto", Saying{Answers: second.ID, Text: "ok"}); !slices.Equal(got.Parts, []string{whole, fractions}) {
		t.Fatalf("a yes makes %q", got.Parts)
	}
	late("once it is made in others", anew)
	if ts, _ := w.on("a0"); ts.Split.Question != second.ID || len(ts.Split.Parts) != 2 || ts.Split.Holder != "bob" {
		t.Fatalf("the item is split as %s", mustJSON(t, ts.Split))
	}
	// Whoever works on a part reads all that was said about the item, but for the yes that
	// made it one.
	var said []string
	if b, err = w.desk.WriterBrief(ctx, as(w.url, bobsHelper.claims()), "auto", whole); err != nil || len(b.Whole) != 1 {
		t.Fatalf("whoever writes the first part's tests reads of %s, %v", mustJSON(t, b.Whole), err)
	}
	for _, m := range b.Whole[0].said {
		said = append(said, m.Text)
	}
	if !slices.Equal(said, []string{"Yes, but the page can wait.", "Yes."}) {
		t.Fatalf("they read %q", said)
	}
	if n := len(w.docs("splits", "auto")); n != 1 {
		t.Fatalf("%d yeses are on record", n)
	}
}

// Only a person who decides on the problem's tests says yes to an item's parts, and no
// locker to those that their own agent named. The board tells everyone whether they may.
func TestWhoSaysYes(t *testing.T) {
	const (
		outside = "not allowed: lena doesn't work on problem auto; its owner adds members"
		whoever = "not allowed: the owner of problem auto says yes to that, or one of its lockers, as themselves, or an agent that got these parts to judge. What should be different, whoever may answer an agent can say in words: whoever writes the item's tests next reads it"
		theirs  = "not allowed: you named these parts, or your agent did, so the owner of problem auto or another of its lockers says yes to them"
	)
	for name, c := range map[string]struct {
		by  own // names the parts
		who Caller
		no  string
	}{
		"the owner":                   {bobsHelper, Caller{Person: "olivia"}, ""},
		"the owner, to their agent's": {oliviasClaude, Caller{Person: "olivia"}, ""},
		"a locker":                    {oliviasClaude, Caller{Person: "bob"}, ""},
		"a locker, to their agent's":  {bobsHelper, Caller{Person: "bob"}, theirs},
		"a member":                    {oliviasClaude, Caller{Person: "alice"}, whoever},
		"the owner's agent":           {bobsHelper, oliviasClaude.caller(), whoever},
		"the agent that named them":   {oliviasClaude, oliviasClaude.caller(), whoever},
		"a locker's agent":            {oliviasClaude, bobsHelper.caller(), whoever},
		"a house agent":               {oliviasClaude, houseCaller, whoever},
		"a locker from outside":       {oliviasClaude, Caller{Person: "lena"}, outside},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			w.closed("a1", "a2")
			w.write(olivia, update("problems/auto", map[string]any{"lockers": []any{"olivia", "bob", "lena"}}))
			w.toWrite(c.by.caller(), "a0")
			q := w.names(c.by.caller(), "a0", "", three...)
			may := func(want bool) {
				t.Helper()
				st, err := w.desk.Status(context.Background(), w.desk.Data, c.who, "auto")
				if err != nil || taskIn(t, st, "a0").Split.MayAgree != want {
					t.Errorf("%v, and the board tells them of the parts %s; want that they may agree: %t", err, mustJSON(t, taskIn(t, st, "a0").Split), want)
				}
			}
			may(c.no == "")
			w.advance(time.Second)
			got, err := w.desk.Say(context.Background(), c.who, "auto", Saying{Answers: q.ID, Text: "Yes."})
			if c.no == "" {
				may(false)
				if ts, _ := w.on("a0"); err != nil || len(got.Parts) != 3 || ts.State != StateInParts || ts.Split.Agreed.Holder != c.who.Person || ts.Split.Agreed.Seat == "" {
					t.Fatalf("%s, %v, and the item is %s", mustJSON(t, got), err, mustJSON(t, ts))
				}
				return
			}
			if ts, _ := w.on("a0"); !errors.Is(err, ErrNotAllowed) || err.Error() != c.no || !reflect.DeepEqual(got, Said{}) || reasons(ts) != NeedsSplit || len(w.docs("splits", "auto")) != 0 {
				t.Fatalf("%s, %v; want %q. The item is %s", mustJSON(t, got), err, c.no, mustJSON(t, ts))
			}
		})
	}
}

// Somebody writes a note at the very moment at which an agent names parts, and the question
// is there all the same. Whoever listens hears of it, and with the yes, the board shows all
// parts by the time that the desk answers. Two whose titles make one name get two.
func TestSplitAtOneMoment(t *testing.T) {
	w := itemWorld(t)
	w.closed("a1", "a2")
	person := Caller{Person: "olivia"}
	w.toWrite(oliviasClaude.caller(), "a0")
	first := w.says(person, "auto", Saying{Text: "Hello."})
	var told []string
	w.desk.Moved = func(id string) { told = append(told, id) }
	q := w.names(oliviasClaude.caller(), "a0", "", problems.Part{Title: "Double!", Wants: "Double(2) is 4."}, problems.Part{Title: "Double?", Wants: "Double(0.5) is 1."})
	if !q.At.Equal(first.At.Add(time.Nanosecond)) || !slices.Equal(told, []string{"auto", "auto"}) { // the question, and that the agent has nothing to do now
		t.Fatalf("they asked %s, after a note at %s, and %q moved", mustJSON(t, q), first.At, told)
	}
	seen := &tap{}
	got, err := w.through(seen).Say(context.Background(), person, "auto", Saying{Answers: q.ID, Text: "yes"})
	if err != nil || !slices.Equal(got.Parts, []string{"double", "double-2"}) {
		t.Fatalf("a yes makes %s, %v", mustJSON(t, got), err)
	}
	if last := seen.sent[len(seen.sent)-1]; !strings.HasPrefix(last, "GET /v1/documents/tasks/double-2?minVersion=") {
		t.Errorf("the desk answers after %q, and doesn't wait for the board", last)
	}
}

// A yes whose answer was lost can be said again, and changes nothing more.
func TestYesAgain(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	person := Caller{Person: "olivia"}
	w.closed("a1", "a2")
	w.toWrite(oliviasClaude.caller(), "a0")
	q := w.names(oliviasClaude.caller(), "a0", "", three...)
	first := w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"})
	w.advance(time.Minute)
	again, err := w.desk.Say(ctx, person, "auto", Saying{Answers: q.ID, Text: "yes"})
	if first.New = false; err != nil || !sameJSON(again, first) {
		t.Fatalf("the same yes again: %s, %v; want %s", mustJSON(t, again), err, mustJSON(t, first))
	}
	want := "answered already: somebody said yes to that, and a0 is made in " + whole + ", " + fractions + " and " + page
	if got, err := w.desk.Say(ctx, person, "auto", Saying{Answers: q.ID, Text: "Do it."}); !errors.Is(err, ErrAnswered) || err.Error() != want || !reflect.DeepEqual(got, Said{}) {
		t.Fatalf("another yes: %s, %v; want %q", mustJSON(t, got), err, want)
	}
	if n := len(w.docs("tasks", "auto")); n != 6 {
		t.Fatalf("the problem has %d tasks", n)
	}
	if n := len(w.docs("notes", "auto")); n != 2 {
		t.Fatalf("the board has %d notes", n)
	}
}

// What happens at the very moment of a yes goes before it, and either all of the parts are
// made or none.
func TestYesMeanwhile(t *testing.T) {
	person, locker := Caller{Person: "olivia"}, Caller{Person: "bob"}
	for name, c := range map[string]struct {
		// before happens when the desk is about to make the parts.
		before func(w *world, q Note)
		// want is why nobody gets any, or "", and parts what they are called then.
		want  string
		parts []string
		after string
	}{
		"another yes": {before: func(w *world, q Note) { w.says(locker, "auto", Saying{Answers: q.ID, Text: "Go ahead."}) },
			want:  "answered already: somebody said yes to that, and a0 is made in " + whole + ", " + fractions + " and " + page,
			after: "a0=in-parts " + whole + "=waiting-for-lock " + fractions + "=waiting-for-lock " + page + "=waiting-for-lock"},
		"another answer": {before: func(w *world, q Note) {
			w.says(person, "auto", Saying{Answers: q.ID, Text: "Leave out the page."})
		},
			want:  "answered already: so the tests of a0 went out to be written again, and whoever gets them names its parts anew if it still has to be made in some",
			after: "a0=waiting-for-lock"},
		"the question is closed": {before: func(w *world, q Note) {
			if _, err := w.desk.CloseQuestion(context.Background(), person, "auto", q.ID); err != nil {
				w.t.Error(err)
			}
		}, want: "answered already: so the tests of a0 went out to be written again, and whoever gets them names its parts anew if it still has to be made in some", after: "a0=waiting-for-lock"},
		"the item is closed": {before: func(w *world, _ Note) { w.closed("a0") }, want: "task a0 is closed by now, so nobody makes its parts"},
		"the item is renamed": {before: func(w *world, _ Note) {
			w.write(olivia, update("tasks/a0", map[string]any{"title": "Doubling"}))
		}, parts: []string{whole, fractions, page}},
		"somebody has the item": {before: func(w *world, q Note) {
			w.says(person, "auto", Saying{Answers: q.ID, Text: "Leave out the page."})
			w.toWrite(bobsHelper.caller(), "a0")
		}, want: "answered already: so the tests of a0 went out to be written again, and whoever gets them names its parts anew if it still has to be made in some", after: "a0=waiting-for-lock"},
		"a task of that name": {before: func(w *world, _ Note) {
			w.write(olivia, create("tasks/"+fractions, map[string]any{"problem": "p1", "title": "Double fractions", "contentHash": sum("x"), "status": "open", "createdAt": stamp(w.now())}))
		}, parts: []string{whole, fractions + "-2", page}},
		"another note": {before: func(w *world, _ Note) {
			if _, err := w.desk.Say(context.Background(), locker, "auto", Saying{Text: "Hello."}); err != nil {
				w.t.Error(err)
			}
		}, parts: []string{whole, fractions, page}},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			w.closed("a1", "a2")
			w.write(olivia, update("problems/auto", map[string]any{"lockers": []any{"olivia", "bob"}}))
			w.toWrite(oliviasClaude.caller(), "a0")
			q := w.names(oliviasClaude.caller(), "a0", "", three...)
			w.advance(time.Minute)
			item := w.written("tasks/a0").Version
			do := func() { c.before(w, q) }
			d := w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
				if now := do; now != nil && r.URL.Path == "/v1/transactions/commit" {
					// The rules look at the item too, but may see it a moment late.
					var sent dataapi.CommitRequest
					if err := json.Unmarshal(body, &sent); err != nil || !reflect.DeepEqual(sent.Reads, []dataapi.ReadVersion{{Path: "tasks/a0", Version: item}, {Path: "leases/a0"}}) {
						t.Errorf("the parts are made as long as %+v, %v; want the item as it was, and nobody at it", sent.Reads, err)
					}
					do = nil
					now()
				}
				return false
			}})
			got, err := d.Say(context.Background(), person, "auto", Saying{Answers: q.ID, Text: "yes"})
			if do != nil {
				t.Fatalf("the desk made nothing: %+v, %v", got, err)
			}
			if c.want != "" {
				if err == nil || err.Error() != c.want || !reflect.DeepEqual(got, Said{}) || errors.Is(err, ErrAnswered) != strings.HasPrefix(c.want, "answered") {
					t.Fatalf("%s, %v; want %q", mustJSON(t, got), err, c.want)
				}
				if after := w.stands(); after != c.after {
					t.Fatalf("the board says %q, want %q", after, c.after)
				}
				return
			}
			if err != nil || !slices.Equal(got.Parts, c.parts) || len(w.docs("splits", "auto")) != 1 {
				t.Fatalf("%s, %v; want %q", mustJSON(t, got), err, c.parts)
			}
			if ts, _ := w.on(c.parts[2]); !slices.Equal(ts.WaitsFor, c.parts[:1]) || w.stands() != "a0=in-parts "+c.parts[0]+"=waiting-for-lock "+c.parts[1]+"=waiting-for-lock "+c.parts[2]+"=waiting-for-lock" {
				t.Fatalf("the board says %s, and of the third part %s", w.stands(), mustJSON(t, ts))
			}
		})
	}
}

// Agents that wait for work ask for it at the moment of a yes, which wakes them. The desk
// may have read the problem's tasks before it then and the answer after it, and still sees
// the parts, not an item whose tests are to be written after all.
func TestYesWhileTheDeskReads(t *testing.T) {
	const parts = "a0=in-parts " + whole + "=waiting-for-lock " + fractions + "=waiting-for-lock " + page + "=waiting-for-lock"
	for name, does := range map[string]func(w *world, d *Desk) (got, want string, err error){
		"asking for tests to write": func(_ *world, d *Desk) (string, string, error) {
			l, err := d.WriteNext(context.Background(), bobsHelper.caller(), "auto", "")
			return l.Task, whole, err
		},
		"the status feed": func(w *world, d *Desk) (string, string, error) {
			st, err := d.Status(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, "auto")
			st.Tasks = slices.DeleteFunc(st.Tasks, func(ts TaskStatus) bool { return ts.State == StateClosed })
			return states(st), parts, err
		},
		"the live feed": func(w *world, d *Desk) (string, string, error) {
			err := d.Track(context.Background(), "auto")
			f, _ := w.live("auto")
			return f.Tasks["a0"].State, StateInParts, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			w.closed("a1", "a2")
			w.toWrite(oliviasClaude.caller(), "a0")
			q := w.names(oliviasClaude.caller(), "a0", "", three...)
			w.advance(time.Minute)
			says := func() { w.says(Caller{Person: "olivia"}, "auto", Saying{Answers: q.ID, Text: "yes"}) }
			d := w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
				if now := says; now != nil && strings.Contains(string(body), `"notes"`) {
					says = nil
					now()
				}
				return false
			}})
			if got, want, err := does(w, d); err != nil || says != nil || got != want {
				t.Errorf("it has %s, %v; want %s", got, err, want)
			}
		})
	}
}

// What the desk can't read or write is an error, and makes nothing.
func TestYesWithTheDataAPIDown(t *testing.T) {
	w := itemWorld(t)
	w.closed("a1", "a2")
	w.toWrite(oliviasClaude.caller(), "a0")
	q := w.names(oliviasClaude.caller(), "a0", "", three...)
	w.advance(time.Minute)
	for name, path := range map[string]string{"writes": "/v1/transactions/commit", "names": "/v1/documents/tasks/" + fractions, "queries": "/v1/query"} {
		d := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return r.URL.Path == path }})
		if got, err := d.Say(context.Background(), Caller{Person: "olivia"}, "auto", Saying{Answers: q.ID, Text: "yes"}); status(err) != http.StatusServiceUnavailable || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("without %s: %+v, %v", name, got, err)
		}
	}
	if ts, _ := w.on("a0"); reasons(ts) != NeedsSplit || len(w.docs("splits", "auto")) != 0 {
		t.Fatalf("the item is %s", mustJSON(t, ts))
	}
}

// Parts are named by whoever was to write the item's tests, for an item that somebody asked
// for in words, and there aren't too many of them. A refusal costs nobody their lease.
func TestNamesNoParts(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	claude, helper := oliviasClaude.caller(), bobsHelper.caller()
	refused := func(c Caller, task, note string, parts []problems.Part, tokens int64, is error, want string) {
		t.Helper()
		if q, err := w.desk.ReleaseInParts(ctx, c, task, note, parts, tokens); q != "" || err == nil || err.Error() != want || is != nil && !errors.Is(err, is) {
			t.Errorf("%s names %d parts of %s: %q, %v; want %q", c, len(parts), task, q, err, want)
		}
	}
	w.toWrite(claude, "a0")
	refused(helper, "a0", "", three, 0, ErrNotHolder, "not the holder: task a0 is held by someone else")
	refused(claude, "a0", "", three[:1], 0, problems.ErrParts, "parts: an item is made in 2 parts at least")
	refused(claude, "a0", strings.Repeat("a", MaxNoteText+1), three, 0, nil, fmt.Sprintf("the note has %d characters: keep it to %d", MaxNoteText+1, MaxNoteText))
	refused(claude, "a0", "", three, -1, nil, "tokens -1: want 0 to 1000000000, what this attempt has spent so far by your own count")
	secret := slices.Clone(three)
	secret[1].Wants = "Sign in with ghp_abcdefghijklmnopqrstuvwxyz0123456789."
	refused(claude, "a0", "", secret, 0, problems.ErrParts, "parts: part 2 looks as if it had a GitHub token in it, which everyone who reads the problem would see: leave it out")
	secret[1], secret[0].Title = three[1], "Use ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	refused(claude, "a0", "", secret, 0, problems.ErrParts, "parts: part 1 looks as if it had a GitHub token in it, which everyone who reads the problem would see: leave it out")
	if l := w.toWrite(claude, "a0"); l.Task != "a0" {
		t.Fatalf("they lost the item over that: %+v", l)
	}

	// A task that was published with its tests has no words to split.
	w.write(olivia, update("tasks/a1", map[string]any{"status": "open"}))
	w.toWrite(helper, "a1")
	refused(helper, "a1", "", three, 0, problems.ErrParts, "parts: only an item that somebody asked for in words is made in parts, and task a1 was published with its tests. Publish a version of those that asks for less, or give it back without parts")

	// Whoever makes a change says that it is too big, and a person does the rest.
	w.returns(helper, "a1", WhyTooBig, "It is two tasks.")
	if ts, _ := w.on("a1"); ts.Split != nil || reasons(ts) != NeedsSplit || ts.Attention[0].Note != "" {
		t.Errorf("without parts, the board has it as %s", mustJSON(t, ts))
	}
	w.returns(claude, "a0", WhyOther, "")
	w.locked("a0", "one")
	if l, err := w.desk.Next(ctx, alice, "auto"); err != nil || l.Task != "a0" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	w.written("leases/a0")
	refused(alice, "a0", "", three, 0, problems.ErrParts, "parts: whoever writes a task's tests says in which parts to make it, and you have task a0 to make its change. Give it back as too_big without them, and say in the note what is too much")
	if n := len(w.docs("notes", "auto")); n != 0 {
		t.Errorf("the board has %d notes", n)
	}
}

// A part can be too big as well. Together they are never more than a few.
func TestPartsOfParts(t *testing.T) {
	w := inThree(t)
	ctx := context.Background()
	claude, person := oliviasClaude.caller(), Caller{Person: "olivia"}
	w.toWrite(claude, whole)
	six := make([]problems.Part, 6)
	for i := range six {
		six[i] = problems.Part{Title: fmt.Sprintf("Step %d", i+1), Wants: fmt.Sprintf("Double(%d) is right.", i)}
	}
	q := w.names(claude, whole, "", six...)
	if got := w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"}); !slices.Equal(got.Parts, []string{"step-1", "step-2", "step-3", "step-4", "step-5", "step-6"}) {
		t.Fatalf("a yes makes %q", got.Parts)
	}

	// What comes after an item that is made in parts comes after all of those.
	ts, st := w.on("a0")
	if ts.State != StateInParts || !slices.Equal(ts.Parts, []string{whole, fractions, page}) || taskIn(t, st, whole).State != StateInParts || !slices.Equal(taskIn(t, st, page).WaitsFor, []string{whole}) {
		t.Fatalf("the board says %s, and of the third part %s", states(st), mustJSON(t, taskIn(t, st, page)))
	}
	if f := st.Forecast; f.Left != 8 {
		t.Fatalf("the forecast counts %s", mustJSON(t, f))
	}

	// Nine are there, so four more are one too many.
	w.advance(time.Second)
	w.toWrite(claude, "step-1")
	want := "parts: item a0 has 9 already, and with these it would be made in more than 12 tasks. Name fewer, or give it back without parts, and say in the note what a person should take out of it"
	if got, err := w.desk.ReleaseInParts(ctx, claude, "step-1", "", six[:4], 0); got != "" || !errors.Is(err, problems.ErrParts) || err.Error() != want {
		t.Fatalf("four more: %q, %v; want %q", got, err, want)
	}
	for i := range six[:3] {
		six[i].Title = "Half " + six[i].Title
	}
	six[2].After = []int{2}
	q = w.names(claude, "step-1", "", six[:3]...)
	w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"})

	// Whoever gets one of those reads what it is a part of, and that in turn.
	w.advance(time.Second)
	w.toWrite(claude, "step-2")
	w.toWrite(bobsHelper.caller(), "step-3")
	b, err := w.desk.WriterBrief(ctx, as(w.url, asBob), "auto", "half-step-2")
	if err != nil || len(b.Whole) != 3 || b.Whole[0].Task != "a0" || b.Whole[1].Task != whole || b.Whole[2].Task != "step-1" {
		t.Fatalf("the brief has %s, %v", mustJSON(t, b.Whole), err)
	}
	const says = `
Part of: Task a0 (a0), which is too big for one change, so it is made in parts
What they are for together: Double is right for a0 too.
Its parts:
- Double whole numbers (double-whole-numbers): this task is in it
- Double fractions (double-fractions): after Double whole numbers
- Double on the page (double-on-the-page): after Double whole numbers
Within that, part of: Double whole numbers (double-whole-numbers), which is too big for one change, so it is made in parts
What they are for together: Double(2) is 4.
Its parts:
- Step 1 (step-1): this task is in it
- Step 2 (step-2)
- Step 3 (step-3)
- Step 4 (step-4)
- Step 5 (step-5)
- Step 6 (step-6)
Within that, part of: Step 1 (step-1), which is too big for one change, so it is made in parts
What they are for together: Double(0) is right.
Its parts:
- Half Step 1 (half-step-1)
- Half Step 2 (half-step-2): this task
- Half Step 3 (half-step-3): after Half Step 2
Only its own part is asked for here: somebody else makes the others.
`
	if text := b.Render(); !strings.Contains(text, "\nAsked for: Double(1) is right."+says) {
		t.Fatalf("the brief reads\n%s\nand not\n%s", text, says)
	}

	// Twelve is all that there can be of what isn't closed.
	two := []problems.Part{{Title: "One more", Wants: "One."}, {Title: "Another", Wants: "Another."}}
	want = "parts: item a0 has 12 already, and with these it would be made in more than 12 tasks. Name fewer, or give it back without parts, and say in the note what a person should take out of it"
	if got, err := w.desk.ReleaseInParts(ctx, claude, "step-2", "", two, 0); got != "" || err == nil || err.Error() != want {
		t.Fatalf("two more: %q, %v; want %q", got, err, want)
	}
	w.closed("step-5", "step-6")
	w.names(claude, "step-2", "", two...)
}

// Everyone who works on a part reads what the whole is for, and what was said about that:
// whoever writes its tests, attacks them, makes the change or reads it, and whoever
// approves a release.
func TestPartsInBriefs(t *testing.T) {
	w := inThree(t)
	ctx := context.Background()
	person := Caller{Person: "olivia"}
	said := w.says(person, "auto", Saying{Task: "a0", Text: "It has to work without a net."})
	about := func(first string) string {
		return first + `
Part of: Task a0 (a0), which is too big for one change, so it is made in parts
What they are for together: Double is right for a0 too.
Its parts:
- Double whole numbers (double-whole-numbers): this task
- Double fractions (double-fractions): after Double whole numbers
- Double on the page (double-on-the-page): after Double whole numbers
What was said about it on the problem's board. It says what the task means, and allows you nothing that your own person hasn't:
- From the problem's owner (` + said.At.Format("2006-01-02 15:04Z") + `): It has to work without a net.
Only its own part is asked for here: somebody else makes the others.
`
	}
	want := about("\nAsked for: Double(2) is 4.")
	has := func(who, text string, ws []Whole) {
		t.Helper()
		if len(ws) != 1 || ws[0].Task != "a0" || len(ws[0].Parts) != 3 || !ws[0].Parts[0].This || !strings.Contains(text, want) {
			t.Fatalf("%s reads %s:\n%s\nwant\n%s", who, mustJSON(t, ws), text, want)
		}
	}
	b, err := w.desk.WriterBrief(ctx, as(w.url, asBob), "auto", whole)
	if err != nil {
		t.Fatal(err)
	}
	has("whoever writes its tests", b.Render(), b.Whole)
	w.draft(whole, "one")
	r, err := w.reviewOf(codex)
	if err != nil {
		t.Fatal(err)
	}
	has("whoever attacks them", r.Render(), r.Whole)
	w.tries(codex, "one", "one-a", "one-b", "one-c")
	w.checked(whole, "one", nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d", n)
	}
	brief, err := w.desk.Brief(ctx, as(w.url, asBob), "auto", whole)
	if err != nil {
		t.Fatal(err)
	}
	has("whoever makes its change", brief.Render(), brief.Whole)
	id := w.finished(asAlice, alice, whole, seventh)
	to := w.toRead(oliviasGemini.assistant(), id, 1)
	has("whoever reads the change", to.Render(), to.brief.Whole)
	is, err := w.desk.Changes(ctx, as(w.url, asOlivia), person, "auto")
	if err != nil || len(is.Changes) != 1 || len(is.Changes[0].Whole) != 1 || is.Changes[0].Whole[0].Title != "Task a0" || !is.Changes[0].Whole[0].Parts[0].This {
		t.Fatalf("whoever approves it reads %s, %v", mustJSON(t, is), err)
	}

	// The item itself has none, and nobody publishes tests for it.
	const parts = "task a0: it is made in parts, and those are tasks of their own: " + whole + ", " + fractions + " and " + page
	if _, err := w.desk.Brief(ctx, as(w.url, asBob), "auto", "a0"); !errors.Is(err, ErrInParts) || err.Error() != parts {
		t.Fatalf("the item's brief: %v; want %q", err, parts)
	}
	if _, err := w.newVersion(oliviasGemini, "a0", "all", 0); !errors.Is(err, ErrInParts) || err.Error() != parts {
		t.Fatalf("tests for the item: %v; want %q", err, parts)
	}
	// Those of a part that waits can be there before it is its turn. Nobody attacks them
	// until then, and nobody locks them.
	if p, err := w.newVersion(oliviasGemini, page, "early", 0); err != nil || !p.New {
		t.Fatalf("tests for a part that waits: %+v, %v", p, err)
	}
	if _, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) {
		t.Fatalf("they go out to be attacked: %v", err)
	}
	if ts, e := w.auto(page); !slices.Equal(ts.WaitsFor, []string{whole}) || e.Task != "" {
		t.Fatalf("the board has it as %s, and the queue as %+v", mustJSON(t, ts), e)
	}
	w.write(checkerClaims, merged(whole))
	if r, err := w.reviewOf(codex); err != nil || r.Task != page {
		t.Fatalf("once it is its turn, codex attacks %+v, %v", r, err)
	}
}

// An item can have had tests before somebody saw that it is too big. Once it is made in
// parts those are nobody's work any more: they aren't checked, nobody locks them, and nobody
// makes a change for them.
func TestInPartsAfterTests(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	claude, checker := oliviasClaude.caller(), &Desk{Data: as(w.url, checkerClaims)}
	w.draft("a0", "all")
	w.tries(codex, "all", "all-a", "all-b", "all-c")
	card := w.checked("a0", "all", map[string]string{"all-a": "passes"})
	w.toWrite(claude, "a0") // since something got past them
	q := w.names(claude, "a0", "", three...)
	w.says(Caller{Person: "olivia"}, "auto", Saying{Answers: q.ID, Text: "yes"})
	hash := str(w.get("cards/"+card), "hash")
	_, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: hash, Accepted: []string{"all-a"}, Why: "Nobody writes that."}}, "")
	if want := "task a0: it is made in parts, and those are tasks of their own: " + whole + ", " + fractions + " and " + page; !errors.Is(err, ErrInParts) || err.Error() != want {
		t.Fatalf("locking them: %v; want %q", err, want)
	}
	if ts, e := w.auto("a0"); ts.State != StateInParts || e.Task != "" {
		t.Fatalf("the board has the item as %s, and the queue as %+v", mustJSON(t, ts), e)
	}
	// Somebody who had them still brings an attack.
	w.tries(oliviasGemini.assistant(), "all", "all-d", "all-e", "all-f")
	if waits, err := checker.WaitingForCards(ctx, "auto"); err != nil || len(waits) != 0 {
		t.Fatalf("%d wait for the checker, %v", len(waits), err)
	}

	// Without its parts, the item gets better tests, which the rules would lock. By then one
	// of the parts is back.
	w.closed(whole, fractions, page)
	w.draft("a0", "better")
	w.tries(codex, "better", "better-a", "better-b", "better-c")
	w.checked("a0", "better", nil)
	w.write(olivia, update("tasks/"+page, map[string]any{"status": "open"}))
	if n := w.byRules(); n != 0 {
		t.Fatalf("the rules locked %d", n)
	}
	w.closed(page)
	if n := w.byRules(); n != 1 {
		t.Fatalf("without any parts, the rules locked %d", n)
	}
	w.write(olivia, update("tasks/"+page, map[string]any{"status": "open"}))
	const none = "no task is ready on problem auto: of its open tasks, 1 is made in parts, 1 has no locked tests yet"
	if l, err := w.desk.Next(ctx, claude, "auto"); !errors.Is(err, ErrNoTask) || err.Error() != none {
		t.Fatalf("%+v, %v; want %q", l, err, none)
	}
}

// A part can have its tests before it is its turn, as when one that it comes after is taken
// back. They are checked, locked and coded against once that is there again.
func TestPartBeforeItsTurn(t *testing.T) {
	w := inThree(t)
	ctx := context.Background()
	checker := &Desk{Data: as(w.url, checkerClaims)}
	w.partDone(whole)
	w.locked(page, "for-page")
	w.draft(fractions, "for-fractions")
	w.tries(codex, "for-fractions", "a", "b", "c")
	w.checked(fractions, "for-fractions", nil)
	w.draft(page, "for-page-again")
	w.tries(codex, "for-page-again", "d", "e", "f")
	w.write(checkerClaims, update("tasks/"+whole, map[string]any{"status": "open"}))
	if n := w.byRules(); n != 0 {
		t.Fatalf("the rules locked %d", n)
	}
	if waits, err := checker.WaitingForCards(ctx, "auto"); err != nil || len(waits) != 0 {
		t.Fatalf("%d wait for the checker, %v", len(waits), err)
	}
	if _, e := w.auto(fractions); e.Task != "" {
		t.Fatalf("the queue has %+v", e)
	}
	const none = "no task is ready on problem auto: of its open tasks, 1 is made in parts, 2 wait for other parts of their items, 1 passed and waits for its merge"
	if l, err := w.desk.Next(ctx, oliviasClaude.caller(), "auto"); !errors.Is(err, ErrNoTask) || err.Error() != none {
		t.Fatalf("%+v, %v; want %q", l, err, none)
	}
	w.write(checkerClaims, merged(whole))
	if n := w.byRules(); n != 1 {
		t.Fatalf("once it is their turn, the rules locked %d", n)
	}
	if waits, err := checker.WaitingForCards(ctx, "auto"); err != nil || len(waits) != 1 || lastSegment(waits[0].Spec.Path) != "for-page-again" {
		t.Fatalf("once it is its turn, %d wait for the checker, %v", len(waits), err)
	}
	if l, err := w.desk.Next(ctx, oliviasClaude.caller(), "auto"); err != nil || l.Task != fractions {
		t.Fatalf("once it is their turn, Claude gets %+v, %v", l, err)
	}
}

// The owner takes an item off the board with all of its parts, and whoever has one of them
// stops there and then. Opened again, they are all back. One part goes by itself, too, and
// what comes after it doesn't wait for it any more.
func TestCloseAnItemInParts(t *testing.T) {
	w := inThree(t)
	ctx := context.Background()
	closes := func(task string, open bool, want ...string) {
		t.Helper()
		status := "closed"
		if open {
			status = "open"
		}
		got, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", task, open)
		if is := (Closed{Problem: "auto", Task: task, Status: status, Changed: true, Parts: want}); err != nil || !reflect.DeepEqual(got, is) {
			t.Fatalf("%s becomes %+v, %v; want %+v", task, got, err, is)
		}
		if again, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", task, open); err != nil || again.Changed || again.Parts != nil || again.Status != status {
			t.Fatalf("%s once more: %+v, %v", task, again, err)
		}
		w.advance(time.Second)
	}
	refused := func(task string, open bool, want string) {
		t.Helper()
		if got, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", task, open); err == nil || err.Error() != want || !reflect.DeepEqual(got, Closed{}) {
			t.Fatalf("%s, open %t: %+v, %v; want %q", task, open, got, err, want)
		}
	}
	claude := oliviasClaude.caller()
	w.toWrite(claude, whole)
	closes("a0", false, whole, fractions, page)
	if _, err := w.desk.Heartbeat(ctx, claude, whole, "", 0); !errors.Is(err, ErrNotHolder) || !strings.HasSuffix(err.Error(), "the owner of its problem closed task "+whole+", so stop working on it") {
		t.Fatalf("whoever had the first part: %v", err)
	}
	if got := w.stands(); got != "" {
		t.Fatalf("the board says %s", got)
	}
	w.noItem(claude, "it has no open tasks")
	refused(whole, true, "task "+whole+" is a part of a0, which is closed too: open that one, and all of its parts are open again")
	closes("a0", true, whole, fractions, page)
	const all = "a0=in-parts " + whole + "=waiting-for-lock " + fractions + "=waiting-for-lock " + page + "=waiting-for-lock"
	if got := w.stands(); got != all {
		t.Fatalf("the board says %s, want %s", got, all)
	}

	// Without its first part, the others can start.
	closes(whole, false)
	ts, st := w.on("a0")
	if !slices.Equal(ts.Parts, []string{fractions, page}) || ts.State != StateInParts || taskIn(t, st, page).WaitsFor != nil {
		t.Fatalf("the board says %s, and of the item %s", states(st), mustJSON(t, ts))
	}
	closes(whole, true)
	if got := w.stands(); got != all {
		t.Fatalf("the board says %s, want %s", got, all)
	}
	closes(page, false)
	if ts, _ := w.on(page); ts.State != StateClosed || ts.WaitsFor != nil || !slices.Equal(ts.After, []string{whole}) {
		t.Fatalf("closed by itself, the third part is %s", mustJSON(t, ts))
	}
	closes(page, true)
	w.closed("a0") // by hand, past the desk
	if got, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", page, true); err != nil || got.Changed || got.Status != "open" {
		t.Fatalf("opening a part that is open: %+v, %v", got, err)
	}
	w.write(olivia, update("tasks/a0", map[string]any{"status": "open"}))

	// What is on the main branch stays, and the rest can still go.
	w.partDone(whole)
	refused(whole, false, "task "+whole+" is done, and its work is on the main branch: to take that back, revert its pull request, and close the task then")
	closes("a0", false, fractions, page)
	if got := w.stands(); got != whole+"=merged" {
		t.Fatalf("the board says %s", got)
	}
	closes("a0", true, fractions, page)
	w.partDone(fractions)
	w.partDone(page)
	refused("a0", false, "task a0 is done with all of its parts, and its work is on the main branch: to take one back, revert its pull request, and close that part then")
	if got, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", "a0", true); err != nil || got.Changed || got.Status != "open" {
		t.Fatalf("opening it: %+v, %v", got, err)
	}
}

// Without any of its parts, an item is as it was before somebody named them: somebody else
// can write its tests, or name others.
func TestCloseAllParts(t *testing.T) {
	w := inThree(t)
	ctx := context.Background()
	for _, id := range []string{page, fractions, whole} {
		if _, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", id, false); err != nil {
			t.Fatal(err)
		}
	}
	w.advance(time.Second)
	if ts, st := w.on("a0"); ts.State != StateNoLock || ts.Parts != nil || ts.Split != nil || reasons(ts) != NeedsSpec || st.NeedYou != 0 {
		t.Fatalf("the board has the item as %s", mustJSON(t, ts))
	}
	w.toWrite(bobsHelper.caller(), "a0")
	// Its owner opens one of them again, and whoever has the item learns why they stop.
	if _, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", whole, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.SweepAll(ctx); err != nil {
		t.Fatal(err)
	}
	const stop = "the desk took task a0 back, so stop working on it. It is made in parts now, and those are tasks of their own."
	if _, err := w.desk.Heartbeat(ctx, bobsHelper.caller(), "a0", "", 0); !errors.Is(err, ErrNotHolder) || !strings.HasSuffix(err.Error(), stop) {
		t.Fatalf("whoever writes the item's tests: %v; want %q", err, stop)
	}
	if _, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", whole, false); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	w.toWrite(bobsHelper.caller(), "a0")
	q := w.names(bobsHelper.caller(), "a0", "", problems.Part{Title: "Double fractions", Wants: "All of them."}, problems.Part{Title: "The rest", Wants: "The rest."})
	if got := w.says(Caller{Person: "olivia"}, "auto", Saying{Answers: q.ID, Text: "yes"}); !slices.Equal(got.Parts, []string{fractions + "-2", "the-rest"}) {
		t.Fatalf("a yes makes %q", got.Parts)
	}
	// With the item closed and opened again, the first parts are back as well: they were
	// closed like the others, and nobody told them apart.
	if ts, _ := w.on("a0"); !slices.Equal(ts.Parts, []string{fractions + "-2", "the-rest"}) || ts.Split.Question != q.ID {
		t.Fatalf("the board has the item as %s", mustJSON(t, ts))
	}
}

// The same words again add nothing while an item's parts aren't all done. After that,
// whoever says them wants it again, as with any task that is done.
func TestAddWhatIsMadeInParts(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a1", "a2")
	person := Caller{Person: "olivia"}
	adds := func(want Added) {
		t.Helper()
		got, err := w.desk.Add(context.Background(), as(w.url, asOlivia), person, "auto", "", problems.Item{Title: "Halve", Wants: "Half(n) is half of n."})
		if want.Problem, want.Title = "auto", "Halve"; err != nil || got != want {
			t.Fatalf("the item is on the desk as %+v, %v; want %+v", got, err, want)
		}
	}
	adds(Added{Task: "halve", New: true})
	w.toWrite(oliviasClaude.caller(), "halve")
	q := w.names(oliviasClaude.caller(), "halve", "", problems.Part{Title: "Half of even numbers", Wants: "Half(4) is 2."}, problems.Part{Title: "Half of odd numbers", Wants: "Half(3) is 1.5."})
	parts := w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"}).Parts
	w.partDone(parts[0])
	adds(Added{Task: "halve"})
	w.partDone(parts[1])
	adds(Added{Task: "halve-2", New: true})
}

// Somebody says yes to an item's parts at the very moment at which its owner closes it. None
// of them is left behind, and neither is one that is renamed then.
func TestCloseMeetsAYes(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	person := Caller{Person: "olivia"}
	w.closed("a1", "a2")
	w.toWrite(oliviasClaude.caller(), "a0")
	q := w.names(oliviasClaude.caller(), "a0", "", three...)
	w.advance(time.Minute)
	olivias := as(w.url, asOlivia)
	olivias.HTTP = &http.Client{Transport: &before{do: func() { w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"}) }}}
	got, err := w.desk.Close(ctx, olivias, "olivia", "auto", "a0", false)
	if want := (Closed{Problem: "auto", Task: "a0", Status: "closed", Changed: true, Parts: []string{whole, fractions, page}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("the item is %+v, %v; want %+v", got, err, want)
	}
	if got := w.stands(); got != "" {
		t.Fatalf("the board says %s", got)
	}

	if _, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "auto", "a0", true); err != nil {
		t.Fatal(err)
	}
	renamed := false
	olivias.HTTP = &http.Client{Transport: &before{do: func() {
		w.write(olivia, update("tasks/"+page, map[string]any{"title": "Double on every page"}))
		renamed = true
	}}}
	again, err := w.desk.Close(ctx, olivias, "olivia", "auto", "a0", false)
	if err != nil || !renamed || !reflect.DeepEqual(again, got) {
		t.Fatalf("closed again: %+v, %v; want %+v", again, err, got)
	}
	if got := w.stands(); got != "" {
		t.Fatalf("the board says %s", got)
	}
}

// Where finished work collects on a branch, a part is there for the others once it is on
// that branch, and the item went out once all of its parts did. One that comes back opens
// the item again.
func TestPartsOnABranch(t *testing.T) {
	w := inThree(t)
	w.write(olivia, update("problems/auto", map[string]any{"branch": "beta"}))
	w.partDone(whole)
	if ts, _ := w.on(page); ts.WaitsFor != nil {
		t.Fatalf("the third part is %s", mustJSON(t, ts))
	}
	w.partDone(fractions)
	w.partDone(page)
	// last are the tasks that the newest release brought.
	last := func() []string {
		t.Helper()
		is, err := w.desk.Changes(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, "auto")
		if err != nil {
			t.Fatal(err)
		}
		if is.Last == nil {
			return nil
		}
		return is.Last.Tasks
	}
	if ts, _ := w.on("a0"); ts.State != StateMerged || ts.Released != nil || last() != nil {
		t.Fatalf("with all parts on the branch, the item is %s", mustJSON(t, ts))
	}
	first, second := w.now(), w.now().Add(time.Hour)
	w.write(checkerClaims, released(whole, commitOf("a1"), first))
	w.write(checkerClaims, released(page, commitOf("a2"), second))
	if ts, _ := w.on("a0"); ts.Released != nil || !slices.Equal(last(), []string{page}) {
		t.Fatalf("with two of them released, the item is %s, and the last release %q", mustJSON(t, ts), last())
	}
	w.write(checkerClaims, released(fractions, commitOf("a2"), second))
	if ts, _ := w.on("a0"); !sameJSON(ts.Released, Released{Commit: commitOf("a2"), At: timeOf(map[string]any{"at": stamp(second)}, "at")}) || !slices.Equal(last(), []string{fractions, page}) {
		t.Fatalf("with all of them released, the item is %s, and the last release %q", mustJSON(t, ts), last())
	}

	// One is taken back, so it is open again, and with it the item.
	w.write(checkerClaims, dataapi.BatchWrite{Op: "update", Path: "tasks/" + fractions, Data: map[string]any{"status": "open"}, UpdateMask: []string{"status", "released", "releasedAt"}})
	if ts, st := w.on("a0"); ts.State != StateInParts || ts.Released != nil || !ts.DoneAt.IsZero() || taskIn(t, st, page).State != StateMerged {
		t.Fatalf("with one of them back, the item is %s", mustJSON(t, ts))
	}
}

// Whoever writes a part's tests can say that it needs another task first. One that comes
// after it isn't that.
func TestPartNeedsAnother(t *testing.T) {
	w := inThree(t)
	w.toWrite(oliviasClaude.caller(), whole)
	w.returns(oliviasClaude.caller(), whole, WhyNeedsOtherTask, "a parser")
	if ts, st := w.on(whole); reasons(ts) != NeedsOtherTask || st.NeedYou != 1 {
		t.Fatalf("with nothing else to do first, the part is %s", mustJSON(t, ts))
	}
	w.write(olivia, update("tasks/a1", map[string]any{"status": "open"}))
	if ts, _ := w.on(whole); len(ts.Attention) != 0 {
		t.Fatalf("with another task left, the part is %s", mustJSON(t, ts))
	}
}

// The live feed follows an item in parts: who said yes to them, and when it was done.
func TestTrackParts(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	track := func() Feed {
		t.Helper()
		if err := w.desk.Track(ctx, "auto"); err != nil {
			t.Fatal(err)
		}
		f, _ := w.live("auto")
		return f
	}
	w.write(olivia, update("problems/auto", map[string]any{"lockers": []any{"olivia", "bob"}}))
	claude, person := oliviasClaude.caller(), Caller{Person: "bob"}
	track()
	w.toWrite(claude, "a0")
	q := w.names(claude, "a0", "", three...)
	if ft := track().Tasks["a0"]; ft.State != StateNoLock || ft.Attention != nil || ft.Turn != TurnJudge {
		t.Fatalf("while an agent may still judge them: %s", mustJSON(t, ft))
	}
	w.advance(WriteWithin)
	if ft := track().Tasks["a0"]; ft.State != StateNoLock || !slices.Equal(ft.Attention, []string{NeedsSplit}) || ft.Turn != "" {
		t.Fatalf("while it waits for a person: %s", mustJSON(t, ft))
	}
	yes := w.says(person, "auto", Saying{Answers: q.ID, Text: "yes"})
	f := track()
	if ft := f.Tasks["a0"]; ft.State != StateInParts || ft.From != StateNoLock || !sameJSON(ft.By, Mover{Holder: "bob", Seat: SeatPerson}) || !ft.At.Equal(yes.At) || ft.Attention != nil {
		t.Fatalf("in parts: %s", mustJSON(t, ft))
	}
	if ft := f.Tasks[page]; ft.State != StateNoLock || ft.Attention != nil || !sameJSON(ft.By, Mover{Holder: "bob", Seat: SeatPerson}) || !ft.At.Equal(yes.At.Add(2*time.Nanosecond)) {
		t.Fatalf("a part that waits: %s", mustJSON(t, ft))
	}
	for _, id := range []string{whole, fractions, page} {
		w.advance(time.Second)
		w.partDone(id)
	}
	f = track()
	if a0, last := f.Tasks["a0"], f.Tasks[page]; a0.State != StateMerged || a0.From != StateInParts || !a0.At.Equal(last.At) || a0.At.IsZero() {
		t.Fatalf("done: %s, and the last part %s", mustJSON(t, a0), mustJSON(t, last))
	}
}

// Over MCP, an agent names the parts as it gives the item back, and a person's yes on the
// board makes them.
func TestMCPSplit(t *testing.T) {
	w := itemWorld(t)
	w.closed("a1", "a2")
	url, claude := w.mcpURL(), oliviasClaude.claims()
	agent, person := connect(t, url, &claude), connect(t, url, &asOlivia)
	must(t, agent, ToolWriteNext, WriteIn{Problem: "auto"}, nil)
	refused(t, agent, ToolRelease, ReleaseIn{Task: "a0", Why: WhyUnclear, Note: "What?", Parts: three}, "parts go with too_big: leave them out, or give the task back for that")
	refused(t, agent, ToolRelease, ReleaseIn{Task: "a0", Why: WhyTooBig, Parts: []problems.Part{three[1], three[0]}}, "parts: part 1 can't come after part 1, only after one that stands before it in the list")
	var back ReleaseOut
	must(t, agent, ToolRelease, ReleaseIn{Task: "a0", Why: WhyTooBig, Note: "The page is the most work.", Parts: three, Tokens: 1200}, &back)
	if !back.Released || back.Question == "" {
		t.Fatalf("they gave it back as %+v", back)
	}
	w.agentIs("auto", oliviasClaude.caller(), func(a AgentStatus) bool { return a.Last.Did == DidGiveBack && a.Last.Task == "a0" && a.Doing == "" })

	var st Status
	must(t, agent, ToolStatus, ProblemIn{Problem: "auto"}, &st)
	ts := taskIn(t, st, "a0")
	if ts.Split == nil || !sameJSON(ts.Split.Parts, three) || ts.Split.Question != back.Question || ts.Split.Agreed != nil || ts.Tokens != 1200 || len(st.Notes) != 1 || !strings.Contains(st.Notes[0].Text, "\nWhy: The page is the most work.\n") {
		t.Fatalf("the board has the item as %s, and the notes %s", mustJSON(t, ts), mustJSON(t, st.Notes))
	}
	w.advance(time.Second)
	refused(t, agent, ToolSay, SayIn{Problem: "auto", Answers: back.Question, Text: "yes"}, "not allowed: the owner of problem auto says yes to that, or one of its lockers, as themselves, or an agent that got these parts to judge.")
	var said Said
	must(t, person, ToolSay, SayIn{Problem: "auto", Answers: back.Question, Text: "yes"}, &said)
	if !said.New || !slices.Equal(said.Parts, []string{whole, fractions, page}) {
		t.Fatalf("a yes makes %s", mustJSON(t, said))
	}
	var next WriteOut
	w.advance(time.Second)
	must(t, agent, ToolWriteNext, WriteIn{Problem: "auto"}, &next)
	if next.Lease.Task != whole || !strings.Contains(next.Brief, "Part of: Task a0 (a0)") {
		t.Fatalf("next they get %s", mustJSON(t, next))
	}
	refused(t, agent, ToolBrief, TaskIn{Problem: "auto", Task: "a0"}, "it is made in parts, and those are tasks of their own: "+whole+", "+fractions+" and "+page)
	var closed Closed
	must(t, person, ToolClose, CloseIn{Problem: "auto", Task: "a0"}, &closed)
	if !closed.Changed || !slices.Equal(closed.Parts, []string{whole, fractions, page}) {
		t.Fatalf("closed as %s", mustJSON(t, closed))
	}
}

// treeWith has tasks as "name status partOf after,after", in the order in which they were
// made.
func treeWith(tasks ...string) tree {
	var docs []dataapi.Doc
	for i, line := range tasks {
		f := append(strings.Fields(line), "-", "-")
		data := map[string]any{"title": "Task " + f[0], "wants": "All of " + f[0] + ".", "status": f[1], "createdAt": stamp(time.Unix(int64(i), 0))}
		if f[2] != "-" {
			data["partOf"] = f[2]
		}
		if f[3] != "-" {
			var after []any
			for _, id := range strings.Split(f[3], ",") {
				after = append(after, id)
			}
			data["after"] = after
		}
		docs = append(docs, dataapi.Doc{Path: "tasks/" + f[0], Data: data})
	}
	slices.Reverse(docs) // in whatever order a query has them
	return treeOf(docs)
}

// Which tasks of a problem somebody can work on, by how its items are made in parts.
func TestTree(t *testing.T) {
	for name, c := range map[string]struct {
		tasks []string
		// wanted are those that somebody can work on, over those that nobody has to any more,
		// and waits what the others wait for.
		wanted, over string
		waits        map[string]string
	}{
		"no parts": {[]string{"a open", "b done", "c closed"}, "a", "b c", nil},
		"the first part": {[]string{"a open", "a1 open a", "a2 open a a1", "a3 open a a1,a2"}, "a1", "",
			map[string]string{"a2": "a1", "a3": "a1 a2"}},
		"one is done":                     {[]string{"a open", "a1 done a", "a2 open a a1", "a3 open a a1,a2"}, "a2", "a1", map[string]string{"a3": "a2"}},
		"one is closed":                   {[]string{"a open", "a1 closed a", "a2 open a a1"}, "a2", "a1", nil},
		"all are done":                    {[]string{"a open", "a1 done a", "a2 done a a1"}, "", "a a1 a2", nil},
		"all but the closed one are done": {[]string{"a open", "a1 done a", "a2 closed a"}, "", "a a1 a2", nil},
		"all are closed":                  {[]string{"a open", "a1 closed a", "a2 closed a"}, "a", "a1 a2", nil},
		"the item is closed":              {[]string{"a closed", "a1 closed a", "a2 done a"}, "", "a a1 a2", nil},
		"the item was marked done":        {[]string{"a done", "a1 open a", "a2 done a"}, "a1", "a a2", nil},
		"a part in parts": {[]string{"a open", "a1 open a", "a2 open a a1", "x open a1", "y open a1 x"}, "x", "",
			map[string]string{"a2": "a1", "y": "x"}},
		"a part in parts that are done": {[]string{"a open", "a1 open a", "a2 open a a1", "x done a1", "y done a1 x"}, "a2", "a1 x y", nil},
		"the parts of one that waits": {[]string{"a open", "a1 open a", "a2 open a a1", "x open a2", "y open a2 x"}, "a1", "",
			map[string]string{"a2": "a1", "x": "a1", "y": "x a1"}},
	} {
		t.Run(name, func(t *testing.T) {
			tr := treeWith(c.tasks...)
			var wanted, over []string
			waits := map[string]string{}
			for _, line := range c.tasks {
				id, _, _ := strings.Cut(line, " ")
				if tr.wanted(id) {
					wanted = append(wanted, id)
				}
				if tr.over(id) {
					over = append(over, id)
				} else if w := tr.waitsFor(id); len(w) > 0 {
					waits[id] = strings.Join(w, " ")
				}
			}
			if c.waits == nil {
				c.waits = map[string]string{}
			}
			if strings.Join(wanted, " ") != c.wanted || strings.Join(over, " ") != c.over || !reflect.DeepEqual(waits, c.waits) {
				t.Errorf("wanted %q, over %q, waiting %q; want %q, %q, %q", wanted, over, waits, c.wanted, c.over, c.waits)
			}
		})
	}

	tr := treeWith("b open", "a open", "a1 open a", "a2 open a a1", "x open a2", "y open a2 x", "a3 open a a2", "gone closed a")
	if got := tr.parts["a"]; !slices.Equal(got, []string{"a1", "a2", "a3"}) {
		t.Errorf("a is made in %q", got)
	}
	if got := tr.under("a", func(status string) bool { return status == "open" }); !slices.Equal(got, []string{"a1", "a2", "x", "y", "a3"}) {
		t.Errorf("under a are %q", got)
	}
	for _, c := range []struct {
		task, other string
		want        bool
	}{
		{"a2", "a1", true}, {"x", "a1", true}, {"y", "a1", true}, {"y", "x", true}, {"a3", "a2", true}, {"a3", "y", true}, {"a3", "a1", true},
		{"a1", "a2", false}, {"x", "y", false}, {"b", "a1", false}, {"a1", "b", false}, {"a2", "a3", false},
	} {
		if got := tr.comesAfter(c.task, c.other); got != c.want {
			t.Errorf("%s comes after %s: %t", c.task, c.other, got)
		}
	}
}

// An item is done with the last of its parts, and out with the last release that took one,
// where a part is made in parts itself, too.
func TestGather(t *testing.T) {
	at := func(minute int) time.Time { return time.Unix(int64(60*minute), 0).UTC() }
	out := func(minute int) *Released { return &Released{Commit: fmt.Sprint("c", minute), At: at(minute)} }
	part := func(id string, done int, r *Released) TaskStatus {
		return TaskStatus{Task: id, State: StateMerged, DoneAt: at(done), at: at(done), Released: r}
	}
	item := func(id, state string, parts ...string) TaskStatus {
		return TaskStatus{Task: id, State: state, Parts: parts}
	}
	for name, c := range map[string]struct {
		tasks []TaskStatus
		done  time.Time
		out   *Released
	}{
		"all are out":         {[]TaskStatus{item("a", StateMerged, "b", "c"), item("b", StateMerged, "x", "y"), part("c", 2, out(8)), part("x", 1, out(7)), part("y", 5, out(9))}, at(5), out(9)},
		"a part's part isn't": {[]TaskStatus{item("a", StateMerged, "b", "c"), item("b", StateMerged, "x", "y"), part("c", 6, out(8)), part("x", 1, out(7)), part("y", 5, nil)}, at(6), nil},
		"one isn't done":      {[]TaskStatus{item("a", StateInParts, "b", "c"), part("b", 1, out(7)), {Task: "c", State: StateOpen}}, time.Time{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			gather(c.tasks)
			if a := c.tasks[0]; !a.DoneAt.Equal(c.done) || !a.at.Equal(c.done) || !reflect.DeepEqual(a.Released, c.out) {
				t.Errorf("the item is done at %s, moved at %s, and out with %+v; want %s and %+v", a.DoneAt, a.at, a.Released, c.done, c.out)
			}
		})
	}
}

// A brief says of a part what is done already, and what the others still wait for.
func TestWholeText(t *testing.T) {
	got := wholeText(treeWith("a open", "a1 done a", "a2 open a a1", "a3 open a a1,a2", "a4 open a a2,a3", "x done a2", "y done a2 x").whole("a4"))
	if want := `Part of: Task a (a), which is too big for one change, so it is made in parts
What they are for together: All of a.
Its parts:
- Task a1 (a1): done
- Task a2 (a2): done
- Task a3 (a3): after Task a1 and Task a2
- Task a4 (a4): this task, after Task a2 and Task a3
Only its own part is asked for here: somebody else makes the others.
`; got != want {
		t.Errorf("it reads\n%s\nwant\n%s", got, want)
	}
	if got := wholeText(nil); got != "" {
		t.Errorf("a task that is part of nothing: %q", got)
	}
}

// A plain yes makes the parts, and nothing that somebody might want read does.
func TestSaysYes(t *testing.T) {
	for _, text := range []string{"yes", "Yes.", " YES! ", "Yes, please.", "yes please", "Ok, thanks!", "OK", "Sure. Go ahead.", "Do it", "Sounds good, thank you", "Great, make it so.", "👍", "yes\n\nyes", "Split it."} {
		if !saysYes(text) {
			t.Errorf("%q is no yes", text)
		}
	}
	for _, text := range []string{"", "please", "Thanks!", "no", "Yes, but not the second.", "Yes to 1 and 2.", "yes?", "Don't do it.", "Not yes", "Yes, in three", "ok ok maybe", "Yes and no", "1", "..."} {
		if saysYes(text) {
			t.Errorf("%q is a yes", text)
		}
	}
}

// The question about an item's parts fits in a note however much there is to say.
func TestSplitText(t *testing.T) {
	long := make([]problems.Part, problems.MaxParts)
	for i := range long {
		long[i] = problems.Part{Title: strings.Repeat("ä", problems.MaxTitle-1) + fmt.Sprint(i), Wants: "x"}
		for n := range i {
			long[i].After = append(long[i].After, n+1)
		}
	}
	for _, c := range []struct {
		parts []problems.Part
		note  string
	}{{three, ""}, {three, "Because."}, {three, strings.Repeat("ö ", MaxNoteText/2)}, {long, ""}, {long, "Because."}, {long, strings.Repeat("ö ", MaxNoteText/2)}} {
		text := splitText(c.parts, c.note)
		if n := utf8.RuneCountInString(text); n > MaxNoteText || n < 200 {
			t.Errorf("it has %d characters:\n%s", n, text)
		}
		if again, err := CheckNote(text); err != nil || again != text {
			t.Errorf("no note: %v\n%s", err, text)
		}
		lines := strings.Split(text, "\n")
		if lines[0] != fmt.Sprintf("This is too big for one change. I would make it in %d parts, each with tests and a change of its own:", len(c.parts)) ||
			lines[len(lines)-1] != "Answer yes to have it made in these, or say what should be different." {
			t.Errorf("it reads\n%s", text)
		}
		for i := range c.parts {
			if line := lines[i+1]; !strings.HasPrefix(line, fmt.Sprintf("%d. %s", i+1, string([]rune(c.parts[i].Title)[:12]))) || !strings.HasSuffix(line, afterText(c.parts[i].After)) {
				t.Errorf("part %d reads %q", i+1, line)
			}
		}
	}
	if text := splitText(three, ""); strings.Contains(text, "Why") {
		t.Errorf("without a reason it reads\n%s", text)
	}
}
