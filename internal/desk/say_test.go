package desk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// says puts something on a problem's board, a moment after what was last said.
func (w *world) says(c Caller, problem string, s Saying) Said {
	w.t.Helper()
	w.advance(time.Second)
	got, err := w.desk.Say(context.Background(), c, problem, s)
	if err != nil {
		w.t.Fatalf("%s says %q: %v", c, s.Text, err)
	}
	checkSchema(w.t, "notes", w.written("notes/"+got.ID).Data)
	return got
}

// there notes that agents were at the desk, for a problem.
func (w *world) there(problem string, cs ...Caller) {
	w.t.Helper()
	for _, c := range cs {
		w.desk.Visited(context.Background(), c, problem, Visit{Did: DidLook})
		w.written("presence/" + presenceID(problem, c.holder(), c.Agent))
	}
}

// board is what everyone reads of p1: its notes, and why it needs a person.
func (w *world) board() Status {
	w.t.Helper()
	return w.feed(&asAlice, alice, "p1", nil)
}

// openQuestion is why a question needs a person, which says of it what line does.
func openQuestion(n Note, line string) Attention {
	return Attention{Reason: NeedsReply, Detail: "An agent asks: " + line, Note: n.ID,
		Fix: "Answer it on the problem's page, or with flyerbase desk say -problem p1 -answers " + n.ID + " -text TEXT."}
}

// An agent asks something about a task. Until somebody answers it, the board
// says that the task needs a person. The answer is for the agent that asked.
func TestAskAndAnswer(t *testing.T) {
	w := newWorld(t)
	if st := w.board(); st.Notes != nil || st.NeedYou != 0 {
		t.Fatalf("a board on which nobody has written: %+v, %d", st.Notes, st.NeedYou)
	}
	if f, _ := w.track(); f.Notes != nil {
		t.Fatalf("its live feed has %+v", f.Notes)
	}

	asked := w.says(bobsAgent, "p1", Saying{Text: "  Which error does Double give\r\nfor a text?\n", Task: "t1", Question: true})
	q := Note{ID: fmt.Sprintf("p1-%d", w.now().UnixNano()), Holder: "bob", Agent: bobsClaude.Sub, Model: bobsClaude.AgentRev, Seat: SeatOwn,
		Task: "t1", Text: "Which error does Double give\nfor a text?", Question: true, At: w.now()}
	if want := (Said{Note: q, New: true}); !sameJSON(asked, want) {
		t.Fatalf("bob's agent asked\n%s\nwant\n%s", mustJSON(t, asked), mustJSON(t, want))
	}
	if open := w.written("notes/" + q.ID).Data["open"]; open != true {
		t.Errorf("the question has open as %v, so it isn't found among those that are", open)
	}
	st := w.board()
	if !sameJSON(st.Notes, []Note{q}) || !reflect.DeepEqual(taskIn(t, st, "t1").Attention, []Attention{openQuestion(q, "Which error does Double give for a text?")}) || st.NeedYou != 1 || len(st.Attention) != 0 {
		t.Fatalf("the board says %s\nand of t1 %+v, %d need a person", mustJSON(t, st.Notes), taskIn(t, st, "t1").Attention, st.NeedYou)
	}
	f, v := w.track()
	if want := (FeedNotes{Newest: q.ID, At: q.At}); f.Notes == nil || !sameJSON(*f.Notes, want) || !slices.Equal(f.Tasks["t1"].Attention, []string{NeedsReply}) {
		t.Fatalf("the live feed has %+v and t1 as %+v, want %+v", f.Notes, f.Tasks["t1"], want)
	}
	if _, again := w.track(); again != v {
		t.Fatalf("the live feed was written again at %d, nothing changed since %d", again, v)
	}

	told := w.says(Caller{Person: "olivia"}, "p1", Saying{Text: "ErrNotANumber.", Answers: q.ID})
	a := Note{ID: fmt.Sprintf("p1-%d", w.now().UnixNano()), Holder: "olivia", Seat: SeatPerson, Task: "t1", Text: "ErrNotANumber.",
		Answers: q.ID, To: presenceID("p1", "bob", bobsClaude.Sub), At: w.now()}
	if want := (Said{Note: a, New: true}); !sameJSON(told, want) {
		t.Fatalf("olivia answered\n%s\nwant\n%s", mustJSON(t, told), mustJSON(t, want))
	}
	q.Answered = a.At
	st = w.board()
	if !sameJSON(st.Notes, []Note{a, q}) || len(taskIn(t, st, "t1").Attention) != 0 || st.NeedYou != 0 {
		t.Fatalf("after the answer the board says %s\nand of t1 %+v, %d need a person", mustJSON(t, st.Notes), taskIn(t, st, "t1").Attention, st.NeedYou)
	}
	if _, there := w.written("notes/" + q.ID).Data["open"]; there {
		t.Error("the question is still among those that are open")
	}
	if f, _ := w.track(); !sameJSON(f.Notes, FeedNotes{Newest: a.ID, At: a.At}) || f.Tasks["t1"].Attention != nil {
		t.Fatalf("the live feed has %+v and t1 as %+v", f.Notes, f.Tasks["t1"])
	}

	// Somebody knows better. The question was answered when it first was.
	better := w.says(bob, "p1", Saying{Text: "No, ErrNotNumeric.", Answers: q.ID, Task: "t1"})
	if st := w.board(); !sameJSON(st.Notes, []Note{better.Note, a, q}) || better.To != a.To {
		t.Fatalf("after another answer the board says %s", mustJSON(t, st.Notes))
	}
}

// A question that names no task is the problem's. The board has what waits
// longest first, and only what agents want to know from a person: a person who
// asks something can ask a person, and an agent that asks another agent waits
// for that one. What a closed task was about can wait.
func TestOpenQuestions(t *testing.T) {
	w := newWorld(t)
	general := w.says(bobsAgent, "p1", Saying{Text: "May I use the network?", Question: true})
	first := w.says(houseCaller, "p1", Saying{Text: "Is t1 about integers?", Question: true, Task: "t1"})
	second := w.says(bobsAgent, "p1", Saying{Text: "Or about floats?", Question: true, Task: "t1"})
	w.says(alice, "p1", Saying{Text: "Who works on t1?", Question: true, Task: "t1"})
	w.there("p1", houseCaller)
	w.says(oliviasClaude.caller(), "p1", Saying{Text: "Are you done?", Question: true, Task: "t1", To: presenceID("p1", "agent:house", "house")})
	w.says(bobsAgent, "p1", Saying{Text: "I start with t1.", Task: "t1"})
	if first.Seat != SeatHouse || first.Holder != "agent:house" || first.Agent != "house" {
		t.Fatalf("a house agent asked as %+v", first.Note)
	}
	st := w.board()
	if want := []Attention{openQuestion(general.Note, general.Text)}; !reflect.DeepEqual(st.Attention, want) {
		t.Errorf("the problem needs a person for\n%+v\nwant\n%+v", st.Attention, want)
	}
	if got, want := taskIn(t, st, "t1").Attention, []Attention{openQuestion(first.Note, first.Text), openQuestion(second.Note, second.Text)}; !reflect.DeepEqual(got, want) {
		t.Errorf("t1 needs a person for\n%+v\nwant\n%+v", got, want)
	}
	if f, _ := w.track(); !slices.Equal(f.Tasks["t1"].Attention, []string{NeedsReply}) {
		t.Errorf("the live feed says that t1 needs %q", f.Tasks["t1"].Attention)
	}
	// It stands beside whatever else the task needs.
	other := w.says(bobsAgent, "p1", Saying{Text: "And t2?", Question: true, Task: "t2"})
	if got := taskIn(t, w.board(), "t2"); reasons(got) != "attack-waiting question" && reasons(got) != "question" || got.Attention[len(got.Attention)-1].Note != other.ID {
		t.Errorf("t2 needs %s", reasons(got))
	}
	// Why it needs a person takes a line. The note has the rest.
	long := w.says(bobsAgent, "p1", Saying{Text: "Which of\n\n" + strings.Repeat("these é ", 40), Question: true, Task: "t3"}).Note
	if got, want := taskIn(t, w.board(), "t3").Attention, []Attention{openQuestion(long, "Which of "+strings.Repeat("these é ", 23)+"these é…")}; !reflect.DeepEqual(got, want) {
		t.Errorf("t3 needs a person for\n%+v\nwant\n%+v", got, want)
	}
	if _, err := w.closeAs("olivia", "t1", false); err != nil {
		t.Fatal(err)
	}
	st = w.feed(&asAlice, alice, "p1", stateIs("t1", StateClosed))
	if got := taskIn(t, st, "t1").Attention; len(got) != 0 {
		t.Errorf("closed, t1 needs a person for %+v", got)
	}
}

// The live feed follows what is said, and not what was said already.
func TestSayMovesTheBoard(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	olivia := Caller{Person: "olivia"}
	var told []string
	w.desk.Moved = func(id string) { told = append(told, id) }
	says := func(c Caller, s Saying) func() (Said, error) {
		return func() (Said, error) { return w.desk.Say(ctx, c, "p1", s) }
	}
	var asked Said
	for _, c := range []struct {
		what string
		do   func() (Said, error)
		want []string
	}{
		{"a question", says(bobsAgent, Saying{Text: "Which?", Question: true}), []string{"p1"}},
		{"the same once more", says(bobsAgent, Saying{Text: "Which?", Question: true}), nil},
		{"not theirs to answer", func() (Said, error) { return w.desk.Say(ctx, alice, "p1", Saying{Text: "This.", Answers: asked.ID}) }, nil},
		{"an answer", func() (Said, error) { return w.desk.Say(ctx, olivia, "p1", Saying{Text: "This.", Answers: asked.ID}) }, []string{"p1"}},
		{"closed, after it was answered", func() (Said, error) { return w.desk.CloseQuestion(ctx, olivia, "p1", asked.ID) }, nil},
		{"another question", says(bobsAgent, Saying{Text: "And then?", Question: true}), []string{"p1"}},
		{"closed", func() (Said, error) { return w.desk.CloseQuestion(ctx, olivia, "p1", asked.ID) }, []string{"p1"}},
		{"closed once more", func() (Said, error) { return w.desk.CloseQuestion(ctx, olivia, "p1", asked.ID) }, nil},
	} {
		w.advance(time.Second)
		told = nil
		got, err := c.do()
		if (err != nil) != (c.what == "not theirs to answer") {
			t.Fatalf("%s: %v", c.what, err)
		}
		if got.Question {
			asked = got
		}
		if !slices.Equal(told, c.want) {
			t.Errorf("%s: told %q, want %q", c.what, told, c.want)
		}
	}
}

// Whoever works on a problem writes on its board, and nobody else does.
func TestWhoSays(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"olivia", "lena"}}))
	w.written("problems/p1")
	ctx := context.Background()
	for _, c := range []Caller{{Person: "olivia"}, alice, bob, bobsAgent, oliviasClaude.caller(), houseCaller} {
		if got := w.says(c, "p1", Saying{Text: "Hello from " + c.String()}); got.To != "" || got.Holder != c.holder() || got.Agent != c.Agent || !got.New {
			t.Errorf("%s says %+v", c, got)
		}
	}
	for _, c := range []Caller{{Person: "mallory"}, {Person: "mallory", Agent: "client:claude-code:mallory"}, {Agent: "stranger"}, {Person: "lena"}} {
		if got, err := w.desk.Say(ctx, c, "p1", Saying{Text: "Hello"}); !errors.Is(err, ErrNotAllowed) || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("%s says %+v, %v", c, got, err)
		}
		if got, err := w.desk.CloseQuestion(ctx, c, "p1", "p1-1"); !errors.Is(err, ErrNotAllowed) || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("%s closes %+v, %v", c, got, err)
		}
	}
	// A public problem is read by anyone, and written on by those who work on it.
	if _, err := w.desk.Say(ctx, alice, "pub", Saying{Text: "Hello"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("alice writes on a problem that isn't hers: %v", err)
	}
	if _, err := w.desk.Say(ctx, alice, "nope", Saying{Text: "Hello"}); err == nil {
		t.Error("she writes on a problem that isn't there")
	}
	if st := w.board(); len(st.Notes) != 6 {
		t.Errorf("%d notes", len(st.Notes))
	}
}

// Who answers an agent, or writes to it, tells a program what to do. Only those
// do whom it has to heed. A person's question anyone answers who works on the
// problem.
func TestWhoAnswers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	person, theirOther, house2 := bob, bobsHelper.caller(), Caller{Agent: "drafter", Model: "drafter-1"}
	owner, ownersAgent, member, membersAgent := Caller{Person: "olivia"}, oliviasClaude.caller(), alice, alicesOpus.caller()
	w.there("p1", bobsAgent)
	mine := w.says(bobsAgent, "p1", Saying{Text: "What is right?", Question: true}).Note
	toBobs := w.says(ownersAgent, "p1", Saying{Text: "Are you done?", Question: true, To: presenceID("p1", "bob", bobsClaude.Sub)}).Note
	theHouses := w.says(houseCaller, "p1", Saying{Text: "Which first?", Question: true}).Note
	alices := w.says(alice, "p1", Saying{Text: "Who does t3?", Question: true}).Note

	const answers = "not allowed: an agent's question is answered by the owner of problem p1, by the person whom the agent works for or by one of the problem's house agents"
	const itself = "not allowed: you asked that yourself. If you know the answer by now, close the question"
	n := 0
	for _, q := range []struct {
		name string
		Note
		refused map[string]string
	}{
		{"bob's agent's", mine, map[string]string{bobsAgent.String(): itself, member.String(): answers, membersAgent.String(): answers}},
		{"the owner's agent's to bob's", toBobs, map[string]string{ownersAgent.String(): itself, member.String(): answers, membersAgent.String(): answers,
			person.String(): answers, theirOther.String(): answers}},
		{"the house agent's", theHouses, map[string]string{houseCaller.String(): itself, member.String(): answers, membersAgent.String(): answers,
			person.String(): answers, theirOther.String(): answers, bobsAgent.String(): answers}},
		{"alice's", alices, nil},
	} {
		for _, c := range []Caller{owner, ownersAgent, person, bobsAgent, theirOther, member, membersAgent, houseCaller, house2} {
			n++
			w.advance(time.Second)
			got, err := w.desk.Say(ctx, c, "p1", Saying{Text: fmt.Sprintf("Answer %d", n), Answers: q.ID})
			if why := q.refused[c.String()]; why != "" {
				if !errors.Is(err, ErrNotAllowed) || err.Error() != why {
					t.Errorf("%s question, answered by %s: %+v, %v; want %q", q.name, c, got, err, why)
				}
				continue
			}
			to := ""
			if q.Agent != "" {
				to = presenceID("p1", q.Holder, q.Agent)
			}
			if err != nil || !got.New || got.To != to {
				t.Errorf("%s question, answered by %s: %+v, %v; want it for %q", q.name, c, got, err, to)
			}
		}
	}
}

// A message for one of the problem's agents comes from those whom it has to
// heed too.
func TestWriteToAnAgent(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.there("p1", bobsAgent, houseCaller)
	w.there("pub", houseCaller)
	bobs, houses, elsewhere := presenceID("p1", "bob", bobsClaude.Sub), presenceID("p1", "agent:house", "house"), presenceID("pub", "agent:house", "house")
	const others = "not allowed: an agent hears from the owner of problem p1, from the person whom it works for and from the problem's house agents. Leave out whom it is for, and everyone reads it"
	none := func(id string) string {
		return "problem p1 has no agent " + id + ": desk_status lists its agents, with their ids"
	}
	for _, c := range []struct {
		from Caller
		to   string
		why  string
	}{
		{Caller{Person: "olivia"}, bobs, ""},
		{oliviasClaude.caller(), bobs, ""},
		{bob, bobs, ""},
		{bobsHelper.caller(), bobs, ""},
		{houseCaller, bobs, ""},
		{alice, bobs, others},
		{alicesOpus.caller(), bobs, others},
		{bobsAgent, bobs, "that is you: leave out whom it is for, and everyone reads it"},
		{Caller{Person: "olivia"}, houses, ""},
		{Caller{Agent: "drafter"}, houses, ""},
		{bob, houses, others},
		{bobsAgent, houses, others},
		{Caller{Person: "olivia"}, elsewhere, none(elsewhere)},
		{Caller{Person: "olivia"}, "p1-nobody", none("p1-nobody")},
	} {
		w.advance(time.Second)
		got, err := w.desk.Say(ctx, c.from, "p1", Saying{Text: "Do t1 next, please.", To: c.to, Task: "t1"})
		if c.why != "" {
			if err == nil || err.Error() != c.why || errors.Is(err, ErrNotAllowed) != (c.why == others) || !reflect.DeepEqual(got, Said{}) {
				t.Errorf("%s to %s: %+v, %v; want %q", c.from, c.to, got, err, c.why)
			}
			continue
		}
		if err != nil || got.To != c.to || got.Task != "t1" || !got.New {
			t.Errorf("%s to %s: %+v, %v", c.from, c.to, got, err)
		}
	}

	// An agent whose person has left the problem isn't there any more.
	w.write(olivia, update("problems/p1", map[string]any{"members": []any{"alice"}}))
	w.written("problems/p1")
	if got, err := w.desk.Say(ctx, Caller{Person: "olivia"}, "p1", Saying{Text: "Still there?", To: bobs}); err == nil || err.Error() != none(bobs) {
		t.Errorf("to an agent that left: %+v, %v", got, err)
	}
}

// What doesn't fit together is refused, and changes nothing.
func TestSayRefusals(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	q := w.says(bobsAgent, "p1", Saying{Text: "What is right?", Question: true, Task: "t1"}).Note
	note := w.says(alice, "p1", Saying{Text: "Good morning."}).Note
	w.write(olivia, update("problems/pub", map[string]any{"members": []any{"bob"}}))
	w.written("problems/pub")
	elsewhere := w.says(bobsAgent, "pub", Saying{Text: "And here?", Question: true}).Note
	owner := Caller{Person: "olivia"}
	for _, c := range []struct {
		name string
		s    Saying
		want string
	}{
		{"nothing", Saying{Text: " \n "}, "the note is empty: say in a few plain sentences what you have to say"},
		{"an answer that asks", Saying{Text: "Why?", Answers: q.ID, Question: true}, "an answer can't be a question as well: answer, and ask in a note of its own"},
		{"an answer to somebody", Saying{Text: "This.", Answers: q.ID, To: "x"}, "an answer goes to whoever asked: leave out whom it is for"},
		{"an answer about another task", Saying{Text: "This.", Answers: q.ID, Task: "t2"},
			"question " + q.ID + " isn't about task t2: leave the task out, and the answer is about what the question is about"},
		{"an answer to a note", Saying{Text: "This.", Answers: note.ID}, "problem p1 has no question " + note.ID + ": desk_status has its notes, with their ids"},
		{"an answer to another problem's question", Saying{Text: "This.", Answers: elsewhere.ID}, "problem p1 has no question " + elsewhere.ID + ": desk_status has its notes, with their ids"},
		{"an answer to nothing", Saying{Text: "This.", Answers: "p1-1"}, "problem p1 has no question p1-1: desk_status has its notes, with their ids"},
		{"a task that isn't there", Saying{Text: "This.", Task: "nope"}, "problem p1 has no task nope"},
		{"another problem's task", Saying{Text: "This.", Task: "pt1"}, "problem p1 has no task pt1"},
	} {
		if got, err := w.desk.Say(ctx, owner, "p1", c.s); err == nil || err.Error() != c.want || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("%s: %+v, %v; want %q", c.name, got, err, c.want)
		}
	}
	for _, id := range []string{note.ID, elsewhere.ID, "p1-1"} {
		if got, err := w.desk.CloseQuestion(ctx, owner, "p1", id); err == nil || err.Error() != "problem p1 has no question "+id+": desk_status has its notes, with their ids" || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("closing %s: %+v, %v", id, got, err)
		}
	}
	if st := w.board(); !sameJSON(st.Notes, []Note{note, q}) {
		t.Errorf("the board says %s", mustJSON(t, st.Notes))
	}
}

// A question that needs no answer any more is closed by whoever asked it, by
// the person whose agent did, or by the problem's owner.
func TestCloseQuestion(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const who = "not allowed: a question is closed by whoever asked it, by the person whom that agent works for or by the owner of problem p1"
	for _, c := range []struct {
		asker, closer Caller
		by            string // who closed it, or nothing if they may not
	}{
		{bobsAgent, bobsAgent, bobsClaude.Sub},
		{bobsAgent, bob, "bob"},
		{bobsAgent, Caller{Person: "olivia"}, "olivia"},
		{bobsAgent, alice, ""},
		{bobsAgent, bobsHelper.caller(), ""},
		{bobsAgent, oliviasClaude.caller(), ""},
		{bobsAgent, houseCaller, ""},
		{houseCaller, houseCaller, "house"},
		{houseCaller, Caller{Agent: "drafter"}, ""},
		{houseCaller, bob, ""},
		{alice, alice, "alice"},
		{alice, alicesOpus.caller(), ""},
		{alice, bob, ""},
	} {
		q := w.says(c.asker, "p1", Saying{Text: "What is right?", Question: true, Task: "t1"}).Note
		w.advance(time.Minute)
		got, err := w.desk.CloseQuestion(ctx, c.closer, "p1", q.ID)
		if c.by == "" {
			if !errors.Is(err, ErrNotAllowed) || err.Error() != who || !reflect.DeepEqual(got, Said{}) {
				t.Errorf("%s closes a question of %s: %+v, %v", c.closer, c.asker, got, err)
			}
			if _, err := w.desk.CloseQuestion(ctx, Caller{Person: "olivia"}, "p1", q.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if q.Answered, q.ClosedBy = w.now(), c.by; err != nil || !sameJSON(got, Said{Note: q, New: true}) {
			t.Fatalf("%s closes a question of %s: %s, %v", c.closer, c.asker, mustJSON(t, got), err)
		}
		doc := w.written("notes/" + q.ID)
		if checkSchema(t, "notes", doc.Data); !sameJSON(noteOf(doc), q) || doc.Data["open"] != nil {
			t.Errorf("the desk has it as %+v", doc.Data)
		}
		st := w.board()
		if len(taskIn(t, st, "t1").Attention) != 0 || !sameJSON(st.Notes[0], q) {
			t.Errorf("closed, t1 needs %+v, and the board says %+v", taskIn(t, st, "t1").Attention, st.Notes[0])
		}
		if f, _ := w.track(); !f.Notes.At.Equal(w.now()) {
			t.Errorf("the live feed doesn't say so: %+v", f.Notes)
		}
		w.advance(time.Minute)
		if got, err := w.desk.CloseQuestion(ctx, c.closer, "p1", q.ID); err != nil || !sameJSON(got, Said{Note: q}) {
			t.Errorf("closed once more: %s, %v", mustJSON(t, got), err)
		}
	}
	// An answer that comes after that is an answer all the same, and doesn't
	// change that it was closed.
	last := w.board().Notes[0]
	w.says(Caller{Person: "olivia"}, "p1", Saying{Text: "42.", Answers: last.ID})
	if got := w.board().Notes[1]; !sameJSON(got, last) || last.ClosedBy == "" {
		t.Errorf("answered later, the question is %+v, was %+v", got, last)
	}
}

// Said again, because the answer of the first call was lost, it is the same
// note, for as long as that is likely to be why, and a question for as long as
// it is open.
func TestSayAgain(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.there("p1", bobsAgent, houseCaller)
	bobsID, housesID := presenceID("p1", "bob", bobsClaude.Sub), presenceID("p1", "agent:house", "house")
	for _, c := range []Caller{bobsAgent, bob} {
		s := Saying{Text: "Is it done?", Question: true, Task: "t1"}
		first := w.says(c, "p1", s)
		w.advance(59 * time.Minute)
		if got, err := w.desk.Say(ctx, c, "p1", s); err != nil || got.New || !sameJSON(got.Note, first.Note) {
			t.Fatalf("%s once more: %+v, %v", c, got, err)
		}
		other := oliviasGemini.caller()
		for what, again := range map[string]struct {
			c Caller
			s Saying
		}{
			"in other words":     {c, Saying{Text: "Is it done yet?", Question: true, Task: "t1"}},
			"about another task": {c, Saying{Text: "Is it done?", Question: true, Task: "t3"}},
			"about none":         {c, Saying{Text: "Is it done?", Question: true}},
			"not as a question":  {c, Saying{Text: "Is it done?", Task: "t1"}},
			"by somebody else":   {other, s},
		} {
			w.advance(time.Millisecond)
			if got, err := w.desk.Say(ctx, again.c, "p1", again.s); err != nil || !got.New || got.ID == first.ID {
				t.Errorf("%s, %s: %+v, %v", c, what, got, err)
			}
			if _, err := w.desk.Say(ctx, again.c, "p1", again.s); err != nil {
				t.Errorf("%s, %s, once more: %v", c, what, err)
			}
		}
		// An answer counts as said before.
		answer := Saying{Text: "Yes.", Answers: first.ID}
		yes := w.says(Caller{Person: "olivia"}, "p1", answer)
		if got, err := w.desk.Say(ctx, Caller{Person: "olivia"}, "p1", answer); err != nil || got.New || !sameJSON(got.Note, yes.Note) {
			t.Errorf("the answer once more: %+v, %v", got, err)
		}
		// The same words are something else as the answer to another question, or
		// to another agent.
		w.advance(time.Millisecond)
		another := w.says(c, "p1", Saying{Text: "Is it green?", Question: true, Task: "t1"})
		if got, err := w.desk.Say(ctx, Caller{Person: "olivia"}, "p1", Saying{Text: "Yes.", Answers: another.ID}); err != nil || !got.New || got.Answers != another.ID {
			t.Errorf("the same answer to another question: %+v, %v", got, err)
		}
		for _, to := range []string{bobsID, housesID} {
			w.advance(time.Millisecond)
			if got, err := w.desk.Say(ctx, Caller{Person: "olivia"}, "p1", Saying{Text: "Go on.", To: to}); err != nil || !got.New || got.To != to {
				t.Errorf("the same words to %s: %+v, %v", to, got, err)
			}
		}
		// Whoever asks once more gets what became of the question.
		w.advance(time.Millisecond)
		if got, err := w.desk.Say(ctx, c, "p1", s); err != nil || got.New || got.ID != first.ID || !got.Answered.Equal(yes.At) {
			t.Errorf("%s asks once more after the answer: %+v, %v", c, got, err)
		}
		w.advance(time.Hour)
		second, err := w.desk.Say(ctx, c, "p1", s)
		if err != nil || !second.New {
			t.Fatalf("%s asks again an hour later: %+v, %v", c, second, err)
		}
		w.advance(5 * time.Hour)
		if got, err := w.desk.Say(ctx, c, "p1", s); err != nil || got.New || !sameJSON(got.Note, second.Note) {
			t.Errorf("%s still waits for the answer: %+v, %v", c, got, err)
		}
		if _, err := w.desk.CloseQuestion(ctx, c, "p1", second.ID); err != nil {
			t.Fatal(err)
		}
		for _, closed := range []string{"hours after they asked it", "at once"} {
			got, err := w.desk.Say(ctx, c, "p1", s)
			if err != nil || !got.New {
				t.Fatalf("%s asks what they had closed %s: %+v, %v", c, closed, got, err)
			}
			if _, err := w.desk.CloseQuestion(ctx, c, "p1", got.ID); err != nil {
				t.Fatal(err)
			}
			w.advance(time.Millisecond)
		}
		w.advance(2 * time.Hour)
		for _, n := range w.board().Notes {
			if n.open() {
				if _, err := w.desk.CloseQuestion(ctx, Caller{Person: "olivia"}, "p1", n.ID); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// An agent that runs wild can't bury what the others say. A person has no such
// limit.
func TestSayTooMuch(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	start := w.now()
	for i := range maxSaid {
		w.says(bobsAgent, "p1", Saying{Text: fmt.Sprintf("Note %d", i)})
		w.says(bob, "p1", Saying{Text: fmt.Sprintf("Note %d", i)})
	}
	w.advance(time.Minute)
	want := "too many notes: you have written 20 on problem p1 within an hour, and the desk takes no more from one agent. It takes another at " +
		stamp(start.Add(time.Hour+2*time.Second)) + ": put into that one what you have to say"
	if got, err := w.desk.Say(ctx, bobsAgent, "p1", Saying{Text: "One more"}); !errors.Is(err, ErrTooMany) || err.Error() != want || !reflect.DeepEqual(got, Said{}) {
		t.Fatalf("one more: %+v, %v; want %q", got, err, want)
	}
	if got, err := w.desk.Say(ctx, bobsAgent, "p1", Saying{Text: "Note 3"}); err != nil || got.New {
		t.Fatalf("the same once more: %+v, %v", got, err)
	}
	w.says(bob, "p1", Saying{Text: "One more"})
	w.says(bobsHelper.caller(), "p1", Saying{Text: "One more"})
	w.mu.Lock()
	w.clock = start.Add(time.Hour + time.Second) // what it said first was a second after the start
	w.mu.Unlock()
	if got, err := w.desk.Say(ctx, bobsAgent, "p1", Saying{Text: "One more"}); err != nil || !got.New {
		t.Fatalf("an hour later: %+v, %v", got, err)
	}

	w.advance(time.Hour)
	var asked []Note
	for i := range maxAsked {
		asked = append(asked, w.says(bobsAgent, "p1", Saying{Text: fmt.Sprintf("Question %d?", i), Question: true}).Note)
		w.says(bob, "p1", Saying{Text: fmt.Sprintf("Question %d?", i), Question: true})
	}
	w.advance(5 * time.Hour)
	want = "too many notes: 5 of your questions on problem p1 are open, and the desk takes no more from one agent. Close one that you need no answer to any more"
	if got, err := w.desk.Say(ctx, bobsAgent, "p1", Saying{Text: "And this?", Question: true}); !errors.Is(err, ErrTooMany) || err.Error() != want || !reflect.DeepEqual(got, Said{}) {
		t.Fatalf("a sixth question: %+v, %v; want %q", got, err, want)
	}
	w.says(bobsAgent, "p1", Saying{Text: "Not a question."})
	w.says(bob, "p1", Saying{Text: "And this?", Question: true})
	w.says(bobsHelper.caller(), "p1", Saying{Text: "And this?", Question: true})
	if _, err := w.desk.CloseQuestion(ctx, bobsAgent, "p1", asked[2].ID); err != nil {
		t.Fatal(err)
	}
	w.says(bobsAgent, "p1", Saying{Text: "And this?", Question: true})
}

// The desk takes plain text that fits, and nothing that looks like a key: a note
// stays, and on a public problem anyone reads it.
func TestCheckNote(t *testing.T) {
	const secret = ", which everyone who reads the problem would see, and nobody can take a note back: leave it out"
	for _, c := range []struct{ name, text, want, err string }{
		{"plain", "Fine.", "Fine.", ""},
		{"lines, tabs and spaces around it", "\n  One\r\n\ttwo  \r\n", "One\n\ttwo", ""},
		{"as long as fits", strings.Repeat("é", 1000), strings.Repeat("é", 1000), ""},
		{"too long", strings.Repeat("é", 1001), "", "the note has 1001 characters: keep it to 1000"},
		{"nothing", "\t\r\n", "", "the note is empty: say in a few plain sentences what you have to say"},
		{"not text", "caf\xe9", "", "the note isn't UTF-8 text"},
		{"a control character", "red \x1b[31m", "", "the note has a control character or an invisible one, which nobody would see"},
		{"a lone carriage return", "one\rtwo", "", "the note has a control character or an invisible one, which nobody would see"},
		{"text that only a model reads", "Fine.\U000e0050\U000e0072", "", "the note has a control character or an invisible one, which nobody would see"},
		{"a key", "Use -----BEGIN RSA PRIVATE KEY-----", "", "the note looks as if it had a private key in it" + secret},
		{"another", "-----BEGIN PRIVATE KEY-----", "", "the note looks as if it had a private key in it" + secret},
		{"GitHub's", "it is ghp_" + strings.Repeat("a1", 18), "", "the note looks as if it had a GitHub token in it" + secret},
		{"GitHub's of the newer kind", "it is github_pat_" + strings.Repeat("a1_", 20), "", "the note looks as if it had a GitHub token in it" + secret},
		{"a model provider's", "with sk-ant-" + strings.Repeat("b2", 20), "", "the note looks as if it had an API key in it" + secret},
		{"Google's", "AIza" + strings.Repeat("c", 35), "", "the note looks as if it had an API key in it" + secret},
		{"Amazon's", "AKIA" + strings.Repeat("D", 16) + ".", "", "the note looks as if it had an API key in it" + secret},
		{"Slack's", "xoxb-1234567890-abc", "", "the note looks as if it had an API key in it" + secret},
		{"a signed token", "Bearer eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJib2IifQ.c2ln", "", "the note looks as if it had an access token in it" + secret},
		{"Google's access token", "ya29." + strings.Repeat("e", 40), "", "the note looks as if it had an access token in it" + secret},
		{"words that are none of them", "The task-1 risk-adjusted sk-learn wrapper, AIzawa and ghp_ files.", "The task-1 risk-adjusted sk-learn wrapper, AIzawa and ghp_ files.", ""},
	} {
		got, err := CheckNote(c.text)
		if got != c.want || c.err == "" && err != nil || c.err != "" && (err == nil || err.Error() != c.err) {
			t.Errorf("%s: %q, %v; want %q, %q", c.name, got, err, c.want, c.err)
		}
	}
}

// Two that write at the same moment both get their note, and two that answer or
// close the same question at once don't undo each other's.
func TestSayAtOnce(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	owner := Caller{Person: "olivia"}
	a, err := w.desk.Say(ctx, alice, "p1", Saying{Text: "First."})
	if err != nil {
		t.Fatal(err)
	}
	b, err := w.desk.Say(ctx, bob, "p1", Saying{Text: "Second."})
	if err != nil || !b.At.Equal(a.At.Add(time.Nanosecond)) || b.ID == a.ID {
		t.Fatalf("at the same moment: %+v and %+v, %v", a, b, err)
	}

	// before runs once, as the desk is about to write: somebody else was
	// quicker.
	var before func()
	d := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool {
		if do := before; do != nil && r.URL.Path == "/v1/batch" {
			before = nil
			do()
		}
		return false
	}})
	q := w.says(bobsAgent, "p1", Saying{Text: "Which?", Question: true}).Note
	before = func() { q.Answered = w.says(bob, "p1", Saying{Text: "This one.", Answers: q.ID}).At }
	got, err := d.Say(ctx, owner, "p1", Saying{Text: "That one.", Answers: q.ID})
	if err != nil || !got.New || got.To == "" {
		t.Fatalf("the second answer: %+v, %v", got, err)
	}
	if doc := w.written("notes/" + q.ID); !sameJSON(noteOf(doc), q) {
		t.Errorf("answered twice, the question is %+v, want %+v", noteOf(doc), q)
	}
	if st := w.board(); len(st.Notes) != 5 || !slices.ContainsFunc(st.Notes, func(n Note) bool { return sameJSON(n, got.Note) }) {
		t.Errorf("the board says %s", mustJSON(t, st.Notes))
	}

	q = w.says(bobsAgent, "p1", Saying{Text: "Which then?", Question: true}).Note
	before = func() { q.Answered = w.says(bob, "p1", Saying{Text: "The last.", Answers: q.ID}).At }
	if got, err := d.CloseQuestion(ctx, owner, "p1", q.ID); err != nil || !sameJSON(got, Said{Note: q}) {
		t.Errorf("closed just after an answer: %s, %v", mustJSON(t, got), err)
	}

	// The question changes, and is still open: it was only the wrong version.
	q = w.says(bobsAgent, "p1", Saying{Text: "And now?", Question: true}).Note
	before = func() { w.write(deskClaims, update("notes/"+q.ID, map[string]any{"readAt": stamp(w.now())})) }
	if got, err = d.Say(ctx, owner, "p1", Saying{Text: "Now that.", Answers: q.ID}); err != nil {
		t.Fatal(err)
	}
	if doc := w.written("notes/" + q.ID); !noteOf(doc).Answered.Equal(got.At) || noteOf(doc).open() {
		t.Errorf("answered at %s, the question is %+v", got.At, noteOf(doc))
	}
}

// Those who keep losing are told so.
func TestSayGivesUp(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	q := w.says(bobsAgent, "p1", Saying{Text: "Which?", Question: true}).Note
	n := 0
	busy := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool {
		if r.URL.Path == "/v1/batch" {
			n++
			w.advance(time.Second)
			w.write(deskClaims, update("notes/"+q.ID, map[string]any{"readAt": stamp(w.now())}))
		}
		return false
	}})
	if got, err := busy.Say(ctx, bob, "p1", Saying{Text: "This.", Answers: q.ID}); err == nil || err.Error() != "others wrote at the same moment: send it again" || !reflect.DeepEqual(got, Said{}) || n != tries {
		t.Errorf("%d tries to answer: %+v, %v", n, got, err)
	}
	n = 0
	if got, err := busy.CloseQuestion(ctx, bob, "p1", q.ID); err == nil || err.Error() != "question "+q.ID+" kept changing; try again" || !reflect.DeepEqual(got, Said{}) || n != tries {
		t.Errorf("%d tries to close: %+v, %v", n, got, err)
	}
}

// The board shows the newest notes, and every question that is open however
// old it is.
func TestNewestNotes(t *testing.T) {
	w := newWorld(t)
	old := w.says(bobsAgent, "p1", Saying{Text: "Did anybody read this?", Question: true}).Note
	w.says(alice, "p1", Saying{Text: "Too old to show."})
	w.advance(time.Hour)
	var writes []dataapi.BatchWrite
	var want []string
	for i := range maxNotes {
		at := w.now().Add(time.Duration(i) * time.Second)
		id := fmt.Sprintf("p1-%d", at.UnixNano())
		writes = append(writes, create("notes/"+id, map[string]any{"problem": "p1", "holder": "alice", "text": fmt.Sprintf("Note %d", i), "createdAt": stamp(at)}))
		want = append(want, id)
	}
	w.write(deskClaims, writes...)
	want = append([]string{old.ID}, want...)
	slices.Reverse(want)
	w.advance(time.Hour)
	got := func() (ids []string) {
		for _, n := range w.board().Notes {
			ids = append(ids, n.ID)
		}
		return ids
	}
	if ids := got(); !slices.Equal(ids, want) {
		t.Fatalf("the board has %d notes, %v; want %v", len(ids), ids, want)
	}
	if f, _ := w.track(); f.Notes.Newest != want[0] || !f.Notes.At.Equal(w.now().Add(-time.Hour+(maxNotes-1)*time.Second)) {
		t.Errorf("the live feed has %+v", f.Notes)
	}
	// An answer to it is among the newest, and the question too old to show.
	a := w.says(bob, "p1", Saying{Text: "Now I did.", Answers: old.ID})
	if ids := got(); !slices.Equal(ids, append([]string{a.ID}, want[:maxNotes-1]...)) {
		t.Errorf("after the answer the board has %d notes, %v", len(ids), ids)
	}
}

// The desk says so when it couldn't write what somebody said, or read what it
// needs for that, and answers only once the board shows it.
func TestSayWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.there("p1", bobsAgent)
	q := w.says(bobsAgent, "p1", Saying{Text: "Which?", Question: true}).Note
	owner := Caller{Person: "olivia"}
	path := func(part string) func(*http.Request, []byte) bool {
		return func(r *http.Request, _ []byte) bool { return strings.Contains(r.URL.Path, part) }
	}
	body := func(part string) func(*http.Request, []byte) bool {
		return func(_ *http.Request, b []byte) bool { return bytes.Contains(b, []byte(part)) }
	}
	for _, c := range []struct {
		name   string
		refuse func(*http.Request, []byte) bool
		do     func(*Desk) (Said, error)
	}{
		{"writing", path("/v1/batch"), func(d *Desk) (Said, error) { return d.Say(ctx, owner, "p1", Saying{Text: "Hello."}) }},
		{"the problem", path("/problems/"), func(d *Desk) (Said, error) { return d.Say(ctx, owner, "p1", Saying{Text: "Hello."}) }},
		{"the question", path("/notes/"), func(d *Desk) (Said, error) { return d.Say(ctx, owner, "p1", Saying{Text: "Hello.", Answers: q.ID}) }},
		{"the task", path("/tasks/"), func(d *Desk) (Said, error) { return d.Say(ctx, owner, "p1", Saying{Text: "Hello.", Task: "t1"}) }},
		{"the agent", path("/presence/"), func(d *Desk) (Said, error) {
			return d.Say(ctx, owner, "p1", Saying{Text: "Hello.", To: presenceID("p1", "bob", bobsClaude.Sub)})
		}},
		{"what was said before", body(`"createdAt"`), func(d *Desk) (Said, error) { return d.Say(ctx, owner, "p1", Saying{Text: "Hello."}) }},
		{"what was asked before", body(`"open"`), func(d *Desk) (Said, error) {
			return d.Say(ctx, bobsAgent, "p1", Saying{Text: "Hello?", Question: true})
		}},
		{"the problem, to close one", path("/problems/"), func(d *Desk) (Said, error) { return d.CloseQuestion(ctx, owner, "p1", q.ID) }},
		{"the question, to close it", path("/notes/"), func(d *Desk) (Said, error) { return d.CloseQuestion(ctx, owner, "p1", q.ID) }},
		{"writing, to close one", path("/v1/batch"), func(d *Desk) (Said, error) { return d.CloseQuestion(ctx, owner, "p1", q.ID) }},
	} {
		if got, err := c.do(w.through(&tap{refuse: c.refuse})); status(err) != http.StatusServiceUnavailable || !reflect.DeepEqual(got, Said{}) {
			t.Errorf("%s fails: %+v, %v", c.name, got, err)
		}
	}
	if st := w.board(); !sameJSON(st.Notes, []Note{q}) {
		t.Fatalf("the board says %s", mustJSON(t, st.Notes))
	}
	for _, part := range []string{`"open"`, `"desc"`} {
		if _, err := w.through(&tap{refuse: func(_ *http.Request, b []byte) bool {
			return bytes.Contains(b, []byte(`"collection":"notes"`)) && bytes.Contains(b, []byte(part))
		}}).Status(ctx, as(w.url, asAlice), alice, "p1"); status(err) != http.StatusServiceUnavailable {
			t.Errorf("a board whose notes can't be read by %s: %v", part, err)
		}
	}

	tapped, told := &tap{}, 0
	d := w.through(tapped)
	d.Moved = func(id string) {
		if id == "p1" {
			told++
		}
	}
	waits := func(id string) {
		t.Helper()
		want := "GET /v1/documents/notes/" + id + "?minVersion="
		if !slices.ContainsFunc(tapped.sent, func(s string) bool { return strings.HasPrefix(s, want) }) {
			t.Errorf("it answered before the board showed it: sent %q, want %s…", tapped.sent, want)
		}
		tapped.sent = nil
	}
	got, err := d.Say(ctx, owner, "p1", Saying{Text: "Hello."})
	if err != nil || told != 1 {
		t.Fatalf("%v, told the live feed %d times", err, told)
	}
	waits(got.ID)
	if _, err := d.CloseQuestion(ctx, owner, "p1", q.ID); err != nil || told != 2 {
		t.Fatalf("%v, told the live feed %d times", err, told)
	}
	waits(q.ID)
}

// Over MCP a person says it as themselves, an agent with any of the scopes for a
// problem's work, and a guest not at all.
func TestMCPSay(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	agent, person := connect(t, url, &bobsClaude), connect(t, url, &asOlivia)
	refused(t, agent, ToolSay, SayIn{Problem: "p1"}, "the note is empty")
	if docs, err := w.desk.Data.QueryLatest(context.Background(), query.Query{Collection: "presence", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: "p1"}}}); err != nil || len(docs) != 0 {
		t.Errorf("an agent that could say nothing: %+v, %v", docs, err)
	}
	var q, a, c Said
	must(t, agent, ToolSay, SayIn{Problem: "p1", Text: "Which error?", Task: "t1", Question: true}, &q)
	if q.Holder != "bob" || q.Agent != bobsClaude.Sub || q.Model != bobsClaude.AgentRev || !q.New || q.Task != "t1" || !q.Question {
		t.Fatalf("bob's agent asked %+v", q)
	}
	// That tells where it is, as whatever else it does here.
	w.did(bobsAgent, DidLook, "")
	w.advance(time.Second)
	must(t, person, ToolSay, SayIn{Problem: "p1", Text: "ErrNaN.", Answers: q.ID}, &a)
	if a.Holder != "olivia" || a.Agent != "" || a.Answers != q.ID || a.To != presenceID("p1", "bob", bobsClaude.Sub) {
		t.Fatalf("olivia answered %+v", a)
	}
	w.advance(time.Second)
	must(t, person, ToolSay, SayIn{Problem: "p1", Text: "Do t3 next.", To: a.To}, nil)
	var st Status
	must(t, agent, ToolStatus, ProblemIn{Problem: "p1"}, &st)
	if len(st.Notes) != 3 || st.Notes[0].To != a.To || st.Notes[1].ID != a.ID || st.Notes[2].Answered.IsZero() {
		t.Fatalf("the board says %s", mustJSON(t, st.Notes))
	}

	must(t, agent, ToolSay, SayIn{Problem: "p1", Text: "And now?", Question: true}, &q)
	for _, in := range []SayIn{{Text: "Never mind."}, {Task: "t1"}, {Question: true}, {Answers: a.Answers}, {To: a.To}} {
		in.Problem, in.Closes = "p1", q.ID
		refused(t, agent, ToolSay, in, "closes goes with the problem alone: close the question, and say what else you have to say in a call of its own")
	}
	must(t, agent, ToolSay, SayIn{Problem: "p1", Closes: q.ID}, &c)
	if c.ID != q.ID || c.ClosedBy != bobsClaude.Sub || !c.New {
		t.Fatalf("closed %+v", c)
	}

	refused(t, connect(t, url, nil), ToolSay, SayIn{Problem: "pub", Text: "Hello."}, "sign in to take tasks")
	refused(t, person, ToolSay, SayIn{Problem: "p1"}, "the note is empty")
	const scopes = "agent cc needs the desk scope, or problems:read and problems:handin, problems:review, problems:spec or problems:plan, to write on a problem's board"
	for scope, ok := range map[string]bool{
		"desk": true, "problems:read problems:handin": true, "problems:read problems:review": true, "problems:read problems:spec": true, "problems:read problems:plan": true,
		"problems:read": false, "problems:handin problems:review problems:spec problems:plan": false,
	} {
		w.advance(time.Second)
		cs := connect(t, url, &caller.Claims{Sub: "cc", Kind: "agent", AgentRev: "cc-1", ActOnBehalf: "alice", Scope: scope})
		if in := (SayIn{Problem: "p1", Text: "Hello with " + strings.ReplaceAll(scope, ":", " ")}); ok {
			must(t, cs, ToolSay, in, nil)
		} else {
			refused(t, cs, ToolSay, in, scopes)
		}
	}
	refused(t, connect(t, url, &deskClaims), ToolSay, SayIn{Problem: "p1", Text: "Hello."}, "a "+string(event.AuthWorkload)+" caller writes nothing on a problem's board")
}
