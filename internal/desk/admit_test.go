package desk

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// holdsMembers has p1 collect its work on a branch, and members' changes wait for olivia.
func (w *world) holdsMembers() {
	w.t.Helper()
	w.write(olivia, update("problems/p1", map[string]any{"branch": "beta", "holdMembers": true}))
}

func (w *world) admit(seen ...Seen) (Admissions, error) {
	w.t.Helper()
	return w.desk.Admit(context.Background(), as(w.url, asOlivia), "olivia", "p1", seen)
}

func tasksOf(cs []Change) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Task)
	}
	return strings.Join(out, " ")
}

func seenOf(cs ...Change) []Seen {
	var out []Seen
	for _, c := range cs {
		out = append(out, Seen{Handin: c.Handin, View: c.View})
	}
	return out
}

// A member's change that passed stays off the list that the branch is made from until
// the problem's owner has looked at it. A house agent's doesn't wait.
func TestMembersChangesWait(t *testing.T) {
	w := newWorld(t)
	w.holdsMembers()
	w.releases = true
	id := w.passed(w.next(alice), seventh)
	l := w.next(Caller{Agent: "house"})
	its := w.handIn(house, Caller{Agent: "house"}, l, "https://github.com/o/r/pull/8")
	w.advance(time.Minute)
	w.verdict(l, its, "pass")
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateVerified))
	t1 := taskIn(t, st, "t1")
	if !st.HoldMembers || t1.State != StateVerified || !reflect.DeepEqual(t1.Hold, &Hold{Maker: "alice"}) || reasons(t1) != NeedsLook || st.NeedYou != 1 ||
		t1.Attention[0].Pull != seventh || !strings.Contains(t1.Attention[0].Detail, "It is by alice, so it waits for the problem's owner to look at it before it goes on beta") ||
		!strings.Contains(t1.Attention[0].Fix, "flyerbase desk admit -problem p1 t1. Or turn it down: flyerbase desk reject -problem p1 -task t1 -why REASON") {
		t.Fatalf("t1 waits as %s, and %d need olivia", mustJSON(t, t1), st.NeedYou)
	}
	if other := taskIn(t, st, l.Task); other.Hold != nil || len(other.Attention) > 0 {
		t.Fatalf("the house agent's waits too: %s", mustJSON(t, other))
	}
	is := w.changes(asOlivia, "olivia")
	if tasksOf(is.Changes) != l.Task || tasksOf(is.Waiting) != "t1" || !is.CanAdmit || is.Waiting[0].Hold == nil || is.Waiting[0].View == "" {
		t.Fatalf("the list is %s", mustJSON(t, is))
	}
	if got := w.changes(asBob, "bob"); got.CanAdmit || tasksOf(got.Waiting) != "t1" {
		t.Fatalf("bob reads %s", mustJSON(t, got))
	}

	// Nothing is late meanwhile, however long it takes, and it can't be released.
	w.onBeta(commitOf("b1"), []BranchChange{{Task: l.Task, Handin: its, Head: passedHead}}, merged(l.Task))
	w.advance(2 * BranchWithin)
	for _, a := range w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil).Attention {
		if a.Reason == NeedsBranch {
			t.Fatalf("the branch is late: %s", a.Detail)
		}
	}
	if _, err := w.approve(seenOf(is.Waiting...), false); err == nil || !strings.Contains(err.Error(), "doesn't wait for a release") {
		t.Fatalf("approved one that waits: %v", err)
	}

	waits := is.Waiting[0]
	for name, c := range map[string]struct {
		seen []Seen
		want string
	}{
		"none":                  {nil, "name at least one change"},
		"unseen":                {[]Seen{{Handin: id}}, "there is something new to see on the change for task t1"},
		"one that needs no yes": {append(seenOf(waits), seenOf(is.Changes...)...), "hand-in " + its + " doesn't wait for your yes"},
		"too many":              {make([]Seen, 101), "those are 101 changes"},
	} {
		if got, err := w.admit(c.seen...); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %+v, %v; want %s", name, got, err, c.want)
		}
	}
	if n := len(w.docs("admissions", "p1")); n != 0 {
		t.Fatalf("%d yeses after refusals", n)
	}
	got, err := w.admit(append(seenOf(waits), seenOf(waits)...)...)
	want := Admissions{Problem: "p1", Changes: []Admission{{Task: "t1", Handin: id, Admitted: Approved{By: "olivia", At: w.now()}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("let on %s, %v; want %s", mustJSON(t, got), err, mustJSON(t, want))
	}
	docs := w.docs("admissions", "p1")
	if len(docs) != 1 || docs[0].Path != "admissions/"+id {
		t.Fatalf("on record: %s", mustJSON(t, docs))
	}
	checkSchema(t, "admissions", docs[0].Data)
	is = w.changes(asOlivia, "olivia")
	if len(is.Waiting) != 0 || tasksOf(is.Changes) != "t1 "+l.Task && tasksOf(is.Changes) != l.Task+" t1" {
		t.Fatalf("after the yes the list is %s", mustJSON(t, is))
	}
	st = w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil)
	if t1 = taskIn(t, st, "t1"); t1.Hold != nil || t1.Admitted == nil || t1.Admitted.By != "olivia" || len(t1.Attention) > 0 || st.NeedYou != 0 {
		t.Fatalf("t1 after the yes: %s", mustJSON(t, t1))
	}
	if _, err := w.admit(seenOf(waits)...); err == nil || !strings.Contains(err.Error(), "you gave it already") {
		t.Fatalf("a second yes: %v", err)
	}
}

// A yes is for one hand-in: after it was turned down, the next one waits again.
func TestAdmitOneHandin(t *testing.T) {
	w := newWorld(t)
	w.holdsMembers()
	w.passed(w.next(alice), seventh)
	is := w.changes(asOlivia, "olivia")
	if _, err := w.admit(seenOf(is.Waiting...)...); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.Reject(context.Background(), as(w.url, asOlivia), "olivia", "p1", is.Waiting[0].Handin, "It logs the token."); err != nil {
		t.Fatal(err)
	}
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateOpen))
	w.advance(time.Minute)
	l := w.waitUntilNext(t, "t1")
	again := w.passed(l, "https://github.com/o/r/pull/9")
	if is = w.changes(asOlivia, "olivia"); len(is.Changes) != 0 || len(is.Waiting) != 1 || is.Waiting[0].Handin != again {
		t.Fatalf("the next hand-in: %s", mustJSON(t, is))
	}
}

// What is on the branch when the problem starts to hold members' changes stays there.
func TestHoldLeavesWhatIsThere(t *testing.T) {
	w := newWorld(t)
	w.collects()
	id := w.passed(w.next(alice), seventh)
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: passedHead}})
	w.holdsMembers()
	is := w.changes(asOlivia, "olivia")
	if tasksOf(is.Changes) != "t1" || len(is.Waiting) != 0 {
		t.Fatalf("the list is %s", mustJSON(t, is))
	}
}

// Whose work a change is: that of whoever made it, and of those who wrote the tests
// that it brings along.
func TestHold(t *testing.T) {
	spec := func(writer, adds string) dataapi.Doc {
		return dataapi.Doc{Data: map[string]any{"writer": writer, "adds": adds}}
	}
	b := &board{specs: map[string]dataapi.Doc{"house": spec("", ""), "olivia": spec("olivia", ""), "bob": spec("bob", ""),
		"on-bob": spec("olivia", "bob"), "both": spec("carol", "on-bob"), "bob-twice": spec("bob", "bob")}}
	p := problem{id: "p1", owner: "olivia", branch: "beta", holdMembers: true}
	for _, c := range []struct {
		maker, spec string
		want        *Hold
	}{
		{"", "house", nil},
		{"olivia", "olivia", nil},
		{"alice", "house", &Hold{Maker: "alice"}},
		{"olivia", "bob", &Hold{Writers: []string{"bob"}}},
		{"", "on-bob", &Hold{Writers: []string{"bob"}}},
		{"alice", "both", &Hold{Maker: "alice", Writers: []string{"carol", "bob"}}},
		{"", "bob-twice", &Hold{Writers: []string{"bob"}}},
	} {
		ts := TaskStatus{Task: "t1", Spec: c.spec, passing: &dataapi.Doc{Path: "handins/h1", Data: map[string]any{"author": c.maker}}}
		if got := b.hold(p, ts); !reflect.DeepEqual(got, c.want) {
			t.Errorf("by %q on tests %s: %+v, want %+v", c.maker, c.spec, got, c.want)
		}
		if got := b.hold(problem{owner: "olivia", branch: "beta"}, ts); got != nil {
			t.Errorf("by %q on tests %s, where nothing waits: %+v", c.maker, c.spec, got)
		}
	}
	ts := TaskStatus{Task: "t1", Spec: "bob", passing: &dataapi.Doc{Path: "handins/h1", Data: map[string]any{}}}
	if a := toAdmit(TaskStatus{Task: "t1", Hold: b.hold(p, ts), passing: ts.passing}, p); !strings.Contains(a[0].Detail, "It brings tests that bob wrote, so it waits") {
		t.Errorf("the board says %q", a[0].Detail)
	}
}

// Only the owner gives the yes, as themselves, and where the problem asks for it.
func TestWhoAdmits(t *testing.T) {
	w := newWorld(t)
	w.holdsMembers()
	w.passed(w.next(alice), seventh)
	is := w.changes(asOlivia, "olivia")
	for who, c := range map[string]caller.Claims{"alice": asAlice, "bob": asBob, "": oliviasClaude.claims()} {
		if _, err := w.desk.Admit(context.Background(), as(w.url, c), who, "p1", seenOf(is.Waiting...)); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%q let it on: %v", who, err)
		}
	}
	at, yes := w.mcpURL(), AdmitIn{Problem: "p1", Changes: seenOf(is.Waiting...)}
	mine := oliviasClaude.claims()
	if res, err := connect(t, at, &mine).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolAdmit, Arguments: yes}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_admit")
	}
	refused(t, connect(t, at, &asBob), ToolAdmit, yes, "only the owner of problem p1 lets changes that wait on its branch")
	var got Admissions
	must(t, connect(t, at, &asOlivia), ToolAdmit, yes, &got)
	if len(got.Changes) != 1 || got.Changes[0].Task != "t1" {
		t.Fatalf("let on %+v", got)
	}

	w.write(olivia, update("problems/p1", map[string]any{"holdMembers": false}))
	if _, err := w.admit(seenOf(is.Waiting...)...); err == nil || !strings.Contains(err.Error(), "its file doesn't set holdMembers") {
		t.Fatalf("where nothing waits: %v", err)
	}
	if n := len(w.docs("admissions", "p1")); n != 1 {
		t.Fatalf("%d yeses", n)
	}
}

// Members write no tests while their changes wait: those would lock, and run on other
// people's machines, before the owner has looked at anything.
func TestHeldMembersWriteNoTests(t *testing.T) {
	const no = "on problem p1, members make changes, attack tests and read what others did, but write no tests"
	p := problem{id: "p1", owner: "olivia", houseAgents: []string{"house"}, lockAfter: 1, branch: "beta", holdMembers: true}
	for _, c := range []Caller{alice, {Person: "bob", Agent: "client:claude-code:bob", Model: "claude-opus-5-6"}} {
		if err := p.writes(c); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), no) {
			t.Errorf("%s may write: %v", c, err)
		}
	}
	for _, c := range []Caller{{Person: "olivia"}, oliviasClaude.caller(), {Agent: "house", Model: oliviasClaude.caller().Model}} {
		if err := p.writes(c); err != nil {
			t.Errorf("%s may not write: %v", c, err)
		}
	}
	w := newWorld(t)
	w.holdsMembers()
	if _, err := w.desk.WriteNext(context.Background(), alice, "p1", ""); err == nil || !strings.Contains(err.Error(), no) {
		t.Errorf("the desk gives alice tests to write: %v", err)
	}
	if _, err := w.publish(asAlice, alice, specBody("p1", "t2")+"# hers\n"); err == nil || !strings.Contains(err.Error(), no) {
		t.Errorf("the desk takes alice's tests: %v", err)
	}
}

// Tests that a member's agent brought against a change don't become the task's own
// because a second agent agrees with them: the next agent on the task would run them
// before the owner has looked at anything. A person's lock on them works as ever.
func TestMembersTestsWaitForAPerson(t *testing.T) {
	w := itemWorld(t)
	w.write(olivia, update("problems/auto", map[string]any{"branch": "beta", "holdMembers": true}))
	w.closed("a0", "a2")
	w.locked("a1", "one")
	gemini := oliviasGemini.assistant()
	id := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	r, err := w.desk.ReadNext(context.Background(), as(w.url, bobsClaude), codex, "auto")
	if err != nil || strings.Count(r.Render(), "\nWho made it, or some of its tests: "+onlyRead+"\n") != 1 {
		t.Fatalf("bob's agent reads, %v:\n%s", err, r.Render())
	}
	spec := w.founds(codex, id, objecting("a1", "one", "TestSeven")).Test.Spec
	card := w.triedOn("a1", spec, nil)
	text := w.toJudge(gemini, spec, 1).Render()
	for _, line := range []string{"Who made it, or some of its tests: " + onlyRead, "Who brought them: " + onlyRead + ". If you agree with them, the change stays until a person locks them"} {
		if strings.Count(text, "\n"+line+"\n") != 1 {
			t.Fatalf("no line %q in\n%s", line, text)
		}
	}
	if out := w.judges(gemini, spec, Judged{Agrees: true, Says: "Right."}); out.SentBack {
		t.Fatalf("the change went back: %s", mustJSON(t, out))
	}
	if n := w.byRules(); n != 0 {
		t.Fatalf("the rules lock %d", n)
	}
	ts := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1")
	if ts.State != StateVerified || reasons(ts) != NeedsLook || !strings.Contains(ts.Attention[0].Fix, "flyerbase desk card -card "+card+" shows, lock those instead") {
		t.Fatalf("a1 is %s", mustJSON(t, ts))
	}
	if out, err := w.yes(as(w.url, asOlivia), card); err != nil || len(out.TurnedDown) != 1 {
		t.Fatalf("olivia locks them: %+v, %v", out, err)
	}
}

// What the owner's own agents and the house brought doesn't wait, and nothing does on
// a problem that doesn't hold members' work.
func TestUnseenTests(t *testing.T) {
	for _, c := range []struct {
		holds  bool
		writer string
		want   bool
	}{{true, "bob", true}, {true, "olivia", false}, {true, "", false}, {false, "bob", false}} {
		p := problem{owner: "olivia", holdMembers: c.holds}
		if got := p.unseenTests(dataapi.Doc{Data: map[string]any{"writer": c.writer}}); got != c.want {
			t.Errorf("holds %v, by %q: %v", c.holds, c.writer, got)
		}
	}
}
