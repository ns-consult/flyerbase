package desk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Where the owner wants the gaps closed, what gets past the tests in the last attack
// sends them back once more, and the version that follows is locked without another.
func TestRulingClosesGaps(t *testing.T) {
	const claude = "writer-claude-2"
	one := version{model: claude, attacks: []attack{{codex, "a! b c"}}}
	two := version{model: claude, attacks: []attack{{codex, "d! e f"}}}
	with := func(v version, how func(*version)) version { how(&v); return v }
	wrong := func(v *version) { v.locked, v.wrong = true, true }
	for _, c := range []struct {
		name     string
		after    int // attacks
		versions []version
		say      string
		round    int
		closes   bool
	}{
		{"the first of two attacks", 2, []version{one}, RulesRewrite, 1, false},
		{"another one is due", 2, []version{one, {model: claude}}, "", 1, false},
		{"something gets past in the last", 2, []version{one, two}, RulesRewrite, 2, false},
		{"nothing gets past in the last", 2, []version{one, {model: claude, attacks: []attack{{codex, "d e f"}}}}, RulesLock, 2, false},
		{"nothing gets past in the first", 2, []version{{model: claude, attacks: []attack{{codex, "a b c"}}}}, RulesLock, 1, false},
		{"the version that follows waits for the checker", 2, []version{one, two, {model: claude}}, "", 2, true},
		{"it catches everything", 2, []version{one, two, {model: claude, earlier: "d a e f b c"}}, RulesLock, 2, true},
		{"something still gets past it", 2, []version{one, two, {model: claude, earlier: "d! a e f b c"}}, RulesLock, 2, true},
		{"something else blocks it", 2, []version{one, two, {model: claude, earlier: "d a e", finding: problems.FindFlaky}}, RulesRewrite, 2, true},
		{"something else and a fake", 2, []version{one, two, {model: claude, earlier: "d! a e", finding: problems.FindFlaky}}, RulesRewrite, 2, true},
		{"none of those fakes fits any more", 2, []version{one, two, {model: claude, earlier: "d? a? e? f? b? c?"}}, RulesAttack, 2, false},
		{"two of them do", 2, []version{one, two, {model: claude, earlier: "d a? e f? b? c?"}}, RulesAttack, 2, false},
		{"three of them do", 2, []version{one, two, {model: claude, earlier: "d a? e! f? b c?"}}, RulesLock, 2, true},
		{"two of them do, and one gets past", 2, []version{one, two, {model: claude, earlier: "d a? e! f? b? c?"}}, RulesRewrite, 2, false},
		{"it had an attack after all", 2, []version{one, two, {model: claude, earlier: "d? a?", attacks: []attack{{codex, "g h i"}}}}, RulesLock, 3, false},
		{"which found something", 2, []version{one, two, {model: claude, earlier: "d? a?", attacks: []attack{{codex, "g! h i"}}}}, RulesRewrite, 3, false},
		{"it brings a program", 2, []version{one, two, {model: claude, earlier: "d a e", brings: "calc/helper.go"}}, RulesRewrite, 2, true},
		{"nor does anybody attack the one after a blocked one", 2, []version{one, two, {model: claude, earlier: "d a e", finding: problems.FindFlaky}, {model: claude, earlier: "d a e"}}, RulesLock, 2, true},
		{"one attack is the last", 1, []version{one}, RulesRewrite, 1, false},
		{"its card leaves out the other tests", 1, []version{with(one, func(v *version) { v.without = true })}, RulesRewrite, 1, false},
		{"the version after one attack", 1, []version{one, {model: claude, earlier: "a b c"}}, RulesLock, 1, true},
		{"an attack that doesn't count", 1, []version{{model: claude, attacks: []attack{{codex, "a! b"}}}, {model: claude}}, "", 0, false},
		{"one that came all the same", 1, []version{one, two}, RulesRewrite, 2, false},
		{"and found nothing", 1, []version{one, {model: claude, attacks: []attack{{codex, "d e f"}}}}, RulesLock, 2, false},
		{"one that mends a locked one after the last attack", 1, []version{with(one, wrong), {model: claude, earlier: "a b c"}}, RulesLock, 1, true},
		{"one that mends a locked one with an attack to come", 2, []version{with(one, wrong), {model: claude}}, "", 1, false},
		{"one that mends the version that nobody attacked", 1, []version{one, with(version{model: claude, earlier: "a b c"}, wrong), {model: claude}}, "", 1, true},
		{"one after a locked one that nobody called wrong", 1, []version{with(one, func(v *version) { v.locked = true }), {model: claude}}, "", 0, false},
	} {
		b, spec := boardOf(t, c.versions)
		b.lockAfter, b.closeGaps = c.after, true
		r := b.ruling(spec)
		if r.say != c.say || r.round != c.round || r.closes != c.closes || b.closes(spec) != c.closes {
			t.Errorf("%s: %q after %d attacks, and nobody attacks it: %v; want %q after %d, and %v", c.name, r.say, r.round, r.closes, c.say, c.round, c.closes)
		}
		if newest := c.versions[len(c.versions)-1]; b.enoughBefore(spec) && c.say != RulesRewrite && strings.Contains(newest.earlier+fmt.Sprint(newest.attacks), "!") {
			t.Errorf("%s: the checker is told that one is enough", c.name)
		}
		waits := len(c.versions[len(c.versions)-1].attacks) == 0 && !c.closes
		if wants := waits && c.say != RulesRewrite; b.unattacked(spec) != waits || b.wantsAttack(spec) != wants {
			t.Errorf("%s: it waits for an attack: %v, and wants one: %v; want %v and %v", c.name, b.unattacked(spec), b.wantsAttack(spec), waits, wants)
		}
		b.closeGaps = false
		if b.closes(spec) {
			t.Errorf("%s: nobody attacks it though its owner doesn't want the gaps closed", c.name)
		}
	}

	// Tests against a change are none of the task's versions before they are locked.
	b, spec := boardOf(t, []version{one, {model: claude}})
	b.lockAfter, b.closeGaps = 1, true
	spec.Data["against"] = "a1-1"
	if b.closes(spec) || !b.unattacked(spec) {
		t.Error("tests against a change close the gaps of the task's own")
	}
}

// Before the checker makes a card, the desk knows whether one fake that gets past the tests
// has the rules send them back, whatever becomes of the others.
func TestOneIsEnough(t *testing.T) {
	const claude = "writer-claude-2"
	one := version{model: claude, attacks: []attack{{codex, "a! b c"}}}
	two := version{model: claude, attacks: []attack{{codex, "d! e f"}}}
	few := version{model: claude, attacks: []attack{{codex, "a! b"}}}
	locked := func(v version, wrong bool) version { v.locked, v.wrong = true, wrong; return v }
	for _, c := range []struct {
		name     string
		after    int // attacks
		closing  bool
		versions []version
		want     bool
	}{
		{"people lock the tests", 0, false, []version{one}, false},
		{"the only attack, and the gaps stay open", 1, false, []version{one}, false},
		{"the only attack", 1, true, []version{one}, true},
		{"the version that follows it", 1, true, []version{one, {model: claude, earlier: "a! b c"}}, false},
		{"another attack on that one, since none of the fakes still fits", 1, true, []version{one, {model: claude, earlier: "a? b? c?", attacks: []attack{{codex, "d! e f"}}}}, true},
		{"the first of two attacks", 2, false, []version{one}, true},
		{"the second", 2, false, []version{one, two}, false},
		{"the second, and the gaps are closed", 2, true, []version{one, two}, true},
		{"the version that follows both", 2, true, []version{one, two, {model: claude, earlier: "a b! c d e f"}}, false},
		{"the first attack didn't count", 2, false, []version{few, two}, true},
		{"nor did the second", 2, false, []version{one, few}, false},
		{"it mends one that was locked", 1, true, []version{locked(one, true), {model: claude, earlier: "a! b c"}}, false},
		{"it mends one that was locked after two attacks", 2, false, []version{one, locked(two, true), {model: claude, attacks: []attack{{codex, "g! h i"}}}}, false},
		{"it follows a locked one that nobody called wrong", 2, false, []version{one, locked(two, false), {model: claude, attacks: []attack{{codex, "g! h i"}}}}, true},
	} {
		b, spec := boardOf(t, c.versions)
		b.lockAfter, b.closeGaps = c.after, c.closing
		if got := b.enoughBefore(spec); got != c.want {
			t.Errorf("%s: one is enough: %v, want %v", c.name, got, c.want)
		}
		if say := b.ruling(spec).say; c.want && say != RulesRewrite {
			t.Errorf("%s: the rules say %q with a fake that gets past the tests", c.name, say)
		}
	}

	// Tests against a change are tried on that too, and no rules send them back.
	b, spec := boardOf(t, []version{one})
	b.lockAfter, b.closeGaps = 1, true
	spec.Data["against"] = "a1-1"
	if b.enoughBefore(spec) {
		t.Error("one is enough for tests against a change")
	}
}

// enoughBefore is oneIsEnough while the spec has no card, which is when the checker asks.
func (b *board) enoughBefore(spec dataapi.Doc) bool {
	id := lastSegment(spec.Path)
	c := b.cards[id]
	delete(b.cards, id)
	defer func() { b.cards[id] = c }()
	return b.oneIsEnough(spec)
}

// closing is autoWorld with an owner who wants the gaps closed that the last of so many
// attacks finds.
func closing(t *testing.T, attacks int) *world {
	t.Helper()
	w := autoWorld(t)
	w.clock = time.Now() // as the Data API stamps the versions
	w.write(olivia, update("problems/auto", map[string]any{"lockAfterAttacks": attacks, "closeGaps": true}))
	return w
}

// asClosing is a task of problem auto in the status feed and its card in the lock queue, both of
// which say that the gaps are closed which the last of so many attacks finds.
func (w *world) asClosing(task string, attacks int) (TaskStatus, QueueCard) {
	w.t.Helper()
	q, err := w.desk.Locks(context.Background(), as(w.url, asOlivia), "olivia", "auto")
	if err != nil || q.LockAfterAttacks != attacks || !q.CloseGaps {
		w.t.Fatalf("auto's queue: %+v, %v", q, err)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	if st.LockAfterAttacks != attacks || !st.CloseGaps {
		w.t.Fatalf("auto's status: %+v", st)
	}
	return taskIn(w.t, st, task), entry(q, task)
}

// cardWaits are the versions on problem auto that wait for the checker's card, each with
// the fakes of earlier ones that it has to run.
func (w *world) cardWaits() string {
	w.t.Helper()
	waits, err := (&Desk{Data: as(w.url, checkerClaims)}).WaitingForCards(context.Background(), "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, cw := range waits {
		names := []string{lastSegment(cw.Spec.Path) + ":"}
		for _, f := range cw.Earlier {
			if string(f.Patch) != patchOf(f.Name) || f.Attack == "" {
				w.t.Fatalf("fake %s of attack %q is\n%s", f.Name, f.Attack, f.Patch)
			}
			names = append(names, f.Name)
		}
		out = append(out, strings.Join(names, " "))
	}
	return strings.Join(out, "; ")
}

// byRulesOn is the lock that the rules put on a card.
func (w *world) byRulesOn(card string) map[string]any {
	w.t.Helper()
	doc, err := w.desk.Data.Get(context.Background(), "locks/"+card+"-rules")
	if err != nil {
		w.t.Fatal(err)
	}
	return doc.Data
}

// One attack, and then nobody but the writer and the checker: the tests come back with
// what got past them, and the version that follows is locked once the checker has tried on
// it all that the attack brought.
func TestGapsAreClosed(t *testing.T) {
	w := closing(t, 1)
	ctx := context.Background()
	w.closed("a2")
	w.draft("a1", "one")
	r, err := w.reviewOf(codex)
	if err != nil || r.Spec != "one" || r.LockAfterAttacks != 1 || !r.CloseGaps || r.Round != 1 {
		t.Fatalf("the review: %+v, %v", r, err)
	}
	if text := r.Render(); !strings.Contains(text, "\nLocks: no person locks these tests. The problem's rules do, once an attack finds nothing that gets past them, or after an attack the version that follows, which nobody attacks. "+
		"This is attack 1, and it counts once 3 new fakes ran. It is the last one: what you don't find stays open\n") {
		t.Fatalf("the review says\n%s", text)
	}
	w.tries(codex, "one", "stub", "constant", "special")
	if _, e := w.asClosing("a1", 1); e.State != CardUnchecked || e.Attacks != 1 || e.Closes {
		t.Fatalf("while the checker checks: %+v", e)
	}
	if waits := w.waits(); len(waits) != 1 || !waits[0].OneIsEnough {
		t.Fatalf("the checker isn't told that one is enough: %+v", waits)
	}
	w.checked("a1", "one", map[string]string{"stub": "passes", "special": "passes"})
	ts, e := w.asClosing("a1", 1)
	if n := w.byRules(); n != 0 || e.Rules != RulesRewrite || e.Round != 1 || e.Closes || reasons(ts) != NeedsSpec ||
		ts.Attention[0].Detail != "2 wrong fixes get past the tests of its newest spec, one: stub, special. That was the last attack: the problem's rules lock the version that follows, and nobody attacks it." {
		t.Fatalf("after the attack the rules lock %d: %+v, %s", n, e, mustJSON(t, ts.Attention))
	}

	b, err := w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a1")
	if text := b.Render(); err != nil || !b.CloseGaps || len(b.ToCatch) != 2 || !strings.Contains(text, "finds nothing that gets past them, or after an attack the version that follows, which nobody attacks. They have had 1 so far, "+
		"so the next version is the one that is locked, with whatever still gets past it on its record. The checker also tries on it what the versions before caught, and nobody tries anything new: what weak-spots lists is yours to close\n") {
		t.Fatalf("its writer reads, %v\n%s", err, text)
	}

	w.draft("a1", "two")
	w.advance(2 * QuietAttack) // by then no attacker is at the desk any more, and nobody is asked for one
	if ts, e = w.asClosing("a1", 1); e.State != CardUnchecked || e.Attacks != 0 || !e.Closes || e.Rules != "" || len(ts.Attention) != 0 {
		t.Fatalf("the version that follows: %+v, %s", e, mustJSON(t, ts.Attention))
	}
	if r, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) {
		t.Fatalf("somebody gets it to attack: %+v, %v", r, err)
	}
	if _, err := w.desk.Attack(ctx, as(w.url, bobsClaude), codex, "auto", "two", attackWith("x", "y", "z"), 0); err == nil ||
		!strings.HasPrefix(err.Error(), "nobody attacks spec two any more: it follows the last attack on task a1's tests") {
		t.Fatalf("an attack on it: %v", err)
	}
	if got := w.cardWaits(); got != "two: stub special constant" || w.waits()[0].OneIsEnough {
		t.Fatalf("the checker's queue: %s, and one is enough: %v", got, w.waits()[0].OneIsEnough)
	}

	// A card that leaves out what the first version caught is as good as none.
	rec, err := w.desk.Data.Get(ctx, "attacks/one-"+lockerID(codex.Agent))
	if err != nil {
		t.Fatal(err)
	}
	c := testCard("auto", "a1", specBody("auto", "a1")+"# two\n", true, problems.RiskLow)
	for _, n := range []string{"stub", "special"} {
		c.Fakes = append(c.Fakes, problems.FakeCheck{Name: n, Attack: lastSegment(rec.Path), Patch: sum(patchOf(n)), Caught: true, Gate: problems.GateMustPass})
	}
	w.card(c, "two", w.now())
	if _, e = w.asClosing("a1", 1); w.byRules() != 0 || e.State != CardUnchecked || !e.Closes || w.cardWaits() != "two: stub special constant" {
		t.Fatalf("a card without constant: %+v, and the checker's queue is %q", e, w.cardWaits())
	}
	if r, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) {
		t.Fatalf("somebody gets it to attack meanwhile: %+v, %v", r, err)
	}

	card := w.checked("a1", "two", nil)
	if ts, e = w.asClosing("a1", 1); e.State != CardReady || !e.Closes || e.Rules != RulesLock || e.Round != 1 || len(ts.Attention) != 0 || len(e.Earlier) != 2 {
		t.Fatalf("with its card: %+v, %s", e, mustJSON(t, ts.Attention))
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if l := w.byRulesOn(card); l["spec"] != "two" || l["attacks"] != 1.0 || l["accepted"] != nil || l["why"] != nil {
		t.Fatalf("the lock: %+v", l)
	}
	if ts, _ = w.asClosing("a1", 1); ts.State != StateOpen || ts.Spec != "two" || ts.LockedAfterAttacks != 1 || ts.Gap != nil {
		t.Fatalf("once it is locked: %+v", ts)
	}

	// An agent that has the task calls it wrong. The version that mends it needs no attack
	// either, and has to catch what the attack brought all the same.
	if l, err := w.desk.Next(ctx, alice, "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	w.returns(alice, "a1", WhySpecSeemsWrong, "It races with its own server.")
	if b, err = w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a1"); err != nil || b.Round != 1 {
		t.Fatalf("whoever mends it reads that it had %d attacks, %v", b.Round, err)
	}
	w.draft("a1", "three")
	if got := w.cardWaits(); got != "three: stub special constant" {
		t.Fatalf("the checker's queue: %s", got)
	}
	if ts, e = w.asClosing("a1", 1); !e.Closes || len(ts.Attention) != 0 {
		t.Fatalf("the version that mends it: %+v, %s", e, mustJSON(t, ts.Attention))
	}

	// This one lets something past that the first version caught. It is locked all the
	// same, and its card says so.
	card = w.checked("a1", "three", map[string]string{"constant": "passes"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if l := w.byRulesOn(card); l["attacks"] != 1.0 || !slices.Equal(strs(l, "accepted"), []string{sum(patchOf("constant"))}) ||
		l["why"] != "The problem's rules lock the version of a task's tests that follows an attack, whatever still gets past it." {
		t.Fatalf("the lock: %+v", l)
	}
	if ts, _ = w.asClosing("a1", 1); ts.State != StateOpen || ts.Spec != "three" || ts.Gap == nil || len(ts.Gap.Fakes) != 1 || ts.Gap.Fakes[0].Name != "constant" {
		t.Fatalf("once it is locked: %+v", ts)
	}
}

// After two attacks the version that follows has to catch what both brought, and only the
// second of them is the last.
func TestGapsAreClosedAfterTwo(t *testing.T) {
	w := closing(t, 2)
	w.closed("a2")
	last := " It is the last one: what you don't find stays open"
	needs := func(want string) {
		t.Helper()
		if ts, e := w.asClosing("a1", 2); w.byRules() != 0 || e.Rules != RulesRewrite || reasons(ts) != NeedsSpec || !strings.HasSuffix(ts.Attention[0].Detail, want) {
			t.Fatalf("%+v, %s; want it to need another version: %s", e, mustJSON(t, ts.Attention), want)
		}
	}
	reads := func(round int, want string) {
		t.Helper()
		b, err := w.desk.WriterBrief(context.Background(), as(w.url, asOlivia), "auto", "a1")
		if text := b.Render(); err != nil || b.Round != round || !strings.Contains(text, "or after 2 attacks the version that follows, which nobody attacks. They have had "+want) {
			t.Fatalf("its writer reads, after %d attacks, %v\n%s", b.Round, err, text)
		}
	}
	reads(0, "none so far\n")
	w.draft("a1", "one")
	if r, err := w.reviewOf(codex); err != nil || r.Round != 1 || strings.Contains(r.Render(), last) {
		t.Fatalf("the first review: %v\n%s", err, r.Render())
	}
	w.tries(codex, "one", "a", "b", "c", "g")
	w.checked("a1", "one", map[string]string{"a": "passes", "g": "untested"})
	needs("It has had 1 of the 2 attacks after which the problem's rules lock the version that follows.")
	reads(1, "1 so far\n")

	w.draft("a1", "two")
	if _, e := w.asClosing("a1", 2); e.Closes || w.cardWaits() != "" {
		t.Fatalf("the second version waits for an attack: %+v, and the checker's queue is %q", e, w.cardWaits())
	}
	if r, err := w.reviewOf(codex); err != nil || r.Spec != "two" || r.Round != 2 || !strings.Contains(r.Render(), last) {
		t.Fatalf("the second review: %v\n%s", err, r.Render())
	}
	w.tries(codex, "two", "d", "e", "f")
	if got := w.cardWaits(); got != "two: a" {
		t.Fatalf("one that is attacked has to catch what got past the first alone: %s", got)
	}
	w.checked("a1", "two", map[string]string{"d": "passes"})
	needs("That was the last attack: the problem's rules lock the version that follows, and nobody attacks it.")
	reads(2, "2 so far, so the next version is the one that is locked, ")

	w.draft("a1", "three")
	if _, e := w.asClosing("a1", 2); !e.Closes || w.cardWaits() != "three: d a e f b c" {
		t.Fatalf("the third version: %+v, and the checker's queue is %q", e, w.cardWaits())
	}
	w.advance(time.Hour)
	card := w.checked("a1", "three", nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if l := w.byRulesOn(card); l["spec"] != "three" || l["attacks"] != 2.0 || l["why"] != nil {
		t.Fatalf("the lock: %+v", l)
	}
}

// Whoever reads a finished change hears that nobody attacked the version of its tests that
// it passed, and only then.
func TestReadsWhereGapsAreClosed(t *testing.T) {
	const line = "\nNot attacked: its tests were written once more after the last attack on them, and nobody tried to get anything past this version. " +
		"So ask what it would still let through, and whether this change is such a fix\n"
	w := closing(t, 1)
	reads := func(task string) string {
		t.Helper()
		id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), task, "https://github.com/flyer/app/pull/"+strings.TrimPrefix(task, "a"))
		r := w.toRead(oliviasGemini.assistant(), id, 1)
		w.founds(oliviasGemini.assistant(), id, Found{Says: "It is right."})
		return r.Render()
	}
	w.draft("a1", "one")
	w.tries(codex, "one", "stub", "constant", "special")
	w.checked("a1", "one", map[string]string{"stub": "passes"})
	w.draft("a1", "two")
	w.checked("a1", "two", map[string]string{"stub": "passes"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if text := reads("a1"); !strings.Contains(text, "whatever still gets past it."+line+"\nSpec file (task.yaml):\n") {
		t.Fatalf("whoever reads a1's change reads\n%s", text)
	}
	w.draft("a2", "three")
	w.tries(codex, "three", "x", "y", "z")
	w.checked("a2", "three", nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if text := reads("a2"); strings.Contains(text, "Not attacked") {
		t.Fatalf("whoever reads a2's change reads\n%s", text)
	}
}

// Where the repository has moved on so far that hardly any fake of the attacks before still
// fits, the version that follows the last one waits for an attack after all.
func TestGapsThatNothingWasTriedOn(t *testing.T) {
	w := closing(t, 1)
	ctx := context.Background()
	w.draft("a1", "one")
	w.tries(codex, "one", "stub", "constant", "special")
	w.checked("a1", "one", map[string]string{"stub": "passes"})
	w.draft("a1", "two")
	w.checked("a1", "two", map[string]string{"stub": "untested", "special": "untested"})
	if ts, e := w.asClosing("a1", 1); w.byRules() != 0 || e.State != CardReady || e.Closes || e.Rules != RulesAttack || e.Round != 1 || len(ts.Attention) != 0 || w.cardWaits() != "" {
		t.Fatalf("with one that ran: %+v, %s, and the checker's queue is %q", e, mustJSON(t, ts.Attention), w.cardWaits())
	}
	w.advance(2 * QuietAttack) // no agent is at the desk any more
	const why = "ince it follows the last attack on its%s tests. But only 1 of the fakes of the attacks before it ran on it, so nothing says how strong it is."
	if ts, _ := w.asClosing("a1", 1); reasons(ts) != NeedsAttack || ts.Attention[0].Detail != "Nobody was to attack its newest spec, two, s"+fmt.Sprintf(why, "") {
		t.Fatalf("the board says %s", mustJSON(t, ts.Attention))
	}
	r, err := w.reviewOf(codex)
	if text := r.Render(); err != nil || r.Spec != "two" || r.Round != 2 || !strings.Contains(text, "\nWhy another attack: Nobody was to attack this version, s"+fmt.Sprintf(why, " task's")+"\n") {
		t.Fatalf("the review: %v\n%s", err, text)
	}
	w.tries(codex, "two", "x", "y", "z")
	if got := w.cardWaits(); got != "two: stub" {
		t.Fatalf("one that is attacked has to catch what got past the first alone: %s", got)
	}
	card := w.checked("a1", "two", map[string]string{"stub": "untested"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if l := w.byRulesOn(card); l["spec"] != "two" || l["attacks"] != 2.0 || l["accepted"] != nil {
		t.Fatalf("the lock: %+v", l)
	}

	// One where a fake still gets past goes back to its writer instead.
	w.draft("a2", "three")
	w.tries(codex, "three", "a", "b", "c")
	w.checked("a2", "three", map[string]string{"a": "passes"})
	w.draft("a2", "four")
	w.checked("a2", "four", map[string]string{"a": "passes", "b": "untested", "c": "untested"})
	if r, err := w.reviewOf(codex); w.byRules() != 0 || !errors.Is(err, ErrNoReview) {
		t.Fatalf("somebody gets it to attack: %+v, %v", r, err)
	}
	if ts, e := w.asClosing("a2", 1); e.Rules != RulesRewrite || reasons(ts) != NeedsSpec {
		t.Fatalf("%+v, %s", e, mustJSON(t, ts.Attention))
	}
	if b, err := w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a2"); err != nil || b.Round != 1 || len(b.ToCatch) != 1 {
		t.Fatalf("its writer reads of %d attacks and %d fakes, %v", b.Round, len(b.ToCatch), err)
	}

	// A person may lock such a version without an attack. Whoever reads a change for it
	// hears that it had none.
	w.draft("a2", "five")
	card = w.checked("a2", "five", map[string]string{"a": "untested", "b": "untested", "c": "untested"})
	if _, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: str(w.get("cards/"+card), "hash")}}, ""); err != nil {
		t.Fatal(err)
	}
	w.closed("a1") // which would come first
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a2", "https://github.com/flyer/app/pull/2")
	if text := w.toRead(oliviasGemini.assistant(), id, 1).Render(); !strings.Contains(text, "\nNot attacked: its tests were written once more after the last attack on them, and nobody tried") {
		t.Fatalf("whoever reads the change reads\n%s", text)
	}
}

// Whoever writes tests gets one more go at them there, for the version that nobody attacks.
func TestGoesWhereGapsAreClosed(t *testing.T) {
	w := closing(t, 1)
	w.closed("a2")
	w.write(olivia, update("problems/auto", map[string]any{"maxAttempts": 2}))
	c := oliviasClaude.caller()
	for range 1 + 1 + 2 {
		w.toWrite(c, "a1")
		w.returns(c, "a1", WhyOutOfTime, "")
	}
	w.noItem(c, "of its open tasks, 1 needs a person")
	if ts, _ := w.asClosing("a1", 1); reasons(ts) != NeedsOverAttempts || ts.Attention[0].Detail != "Its tests went out to be written 4 times, and no version of them is locked." {
		t.Fatalf("a1 needs %s", mustJSON(t, ts.Attention))
	}
}
