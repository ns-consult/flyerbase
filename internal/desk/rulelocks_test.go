package desk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

var (
	// writer is the house agent that drafts problem auto's specs, on Claude,
	// and codex attacks them for bob, on a model of another family.
	writer = caller.Claims{Sub: "writer", Kind: "agent", AgentRev: "writer-claude-2", Scope: "problems:read problems:spec"}
	codex  = Assistant{Agent: "client:codex:bob", Person: "bob", Model: "gpt-5.1"}
)

// autoWorld is newWorld with problem auto on its desk, whose rules lock a
// task's tests after two attacks at most, and its open tasks a1 and a2.
func autoWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.write(olivia, create("problems/auto", map[string]any{"owner": "olivia", "title": "Runs itself", "members": []any{"alice", "bob"},
		"lockers": []any{"olivia"}, "houseAgents": []any{"writer", "house"}, "lockAfterAttacks": 2}))
	w.write(olivia, create("tasks/a1", map[string]any{"problem": "auto", "title": "Task a1", "contentHash": sum("a1"), "status": "open", "createdAt": stamp(w.now())}),
		create("tasks/a2", map[string]any{"problem": "auto", "title": "Task a2", "contentHash": sum("a2"), "status": "open", "createdAt": stamp(w.now().Add(time.Minute))}))
	return w
}

// draft has the writer publish a version of a task's spec on problem auto.
func (w *world) draft(task, id string) {
	w.t.Helper()
	w.draftAs(writer, task, id)
}

func (w *world) draftAs(c caller.Claims, task, id string) {
	w.t.Helper()
	w.put(c, task, id, specBody("auto", task)+"# "+id+"\n")
}

// put writes a version of a task's spec to the Data API, past what the desk
// refuses to publish.
func (w *world) put(c caller.Claims, task, id, body string) {
	w.t.Helper()
	data := map[string]any{"problem": "auto", "task": task, "hash": sum(body), "body": body,
		"files": map[string]any{"tests/double_test.go": lockedTest, "tests/more": lockedTest}}
	person := c.Sub
	if c.Kind == "agent" {
		data["agent"], data["model"], person = c.Sub, c.AgentRev, c.ActOnBehalf
	}
	if person != "" {
		data["writer"] = person
	}
	w.write(c, create("specs/"+id, data))
}

// bringing is a spec's file with one more locked file, which the checker puts
// at path. It has the same text as the test.
func bringing(spec, path string) string {
	return strings.Replace(spec, "    files:\n", "    files:\n    - path: "+path+"\n      source: tests/more\n      sha256: "+sum(lockedTest)+"\n", 1)
}

// tries has an assistant attack a spec on problem auto with a fake of each
// name, or for again=stub with stub's patch under the name again.
func (w *world) tries(a Assistant, spec string, names ...string) problems.AttackRecord {
	w.t.Helper()
	rec, err := w.desk.Attack(context.Background(), as(w.url, bobsClaude), a, "auto", spec, attackWith(names...), 0)
	if err != nil {
		w.t.Fatalf("%s attacks %s: %v", a.Agent, spec, err)
	}
	return rec
}

func attackWith(names ...string) problems.Attack {
	var atk problems.Attack
	for _, n := range names {
		name, of, same := strings.Cut(n, "=")
		if !same {
			of = name
		}
		atk.Fakes = append(atk.Fakes, problems.AttackFake{Name: name, Kind: problems.FakeSpecialCase, Patch: patchOf(of)})
	}
	return atk
}

// checked has the checker write its card on a spec of problem auto, with
// every attack on it and the fakes that earlier versions let through. The
// tests catch every fake but the ones in how, each name of which "passes" or
// is "untested".
func (w *world) checked(task, spec string, how map[string]string, more ...problems.Finding) string {
	w.t.Helper()
	ctx := context.Background()
	waits, err := (&Desk{Data: as(w.url, checkerClaims)}).WaitingForCards(ctx, "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	i := slices.IndexFunc(waits, func(cw CardWait) bool { return lastSegment(cw.Spec.Path) == spec })
	if i < 0 {
		w.t.Fatalf("%s doesn't wait for a card", spec)
	}
	docs, err := w.desk.Data.QueryLatest(ctx, query.Query{Collection: "attacks", Where: []query.Filter{{Field: "spec", Op: "==", Value: spec}}})
	if err != nil {
		w.t.Fatal(err)
	}
	c := testCard("auto", task, str(waits[i].Spec.Data, "body"), true, problems.RiskLow)
	run := func(name, attack, patch string) {
		fc := problems.FakeCheck{Name: name, Attack: attack, Patch: sum(patch)}
		switch how[name] {
		case "passes":
			more = append(more, problems.Finding{Kind: problems.FindFakePasses, Blocks: true, Subject: name, Detail: "Fake " + name + " passes every gate."})
		case "untested":
			fc.Untested, fc.Gate, fc.Detail = true, problems.GateApply, "error: patch failed:\n  calc/calc.go:3"
		default:
			fc.Caught, fc.Gate, fc.Detail = true, problems.GateMustPass, "./calc TestDouble failed"
		}
		c.Fakes = append(c.Fakes, fc)
	}
	for _, f := range waits[i].Earlier {
		run(f.Name, f.Attack, string(f.Patch))
	}
	for _, doc := range docs {
		rec := attackOf(doc)
		atk, err := rec.Open()
		if err != nil {
			w.t.Fatal(err)
		}
		c.Assistants = append(c.Assistants, problems.AssistantCheck{Attack: rec.ID, Hash: rec.Hash, Agent: rec.Assistant, Person: rec.Person, Model: rec.Model,
			Family: problems.ModelFamily(rec.Model), WriterModel: rec.WriterModel, WriterFamily: problems.ModelFamily(rec.WriterModel)})
		for _, f := range atk.Fakes {
			run(f.Name, rec.ID, f.Patch)
		}
	}
	for _, f := range more {
		c.Lockable = c.Lockable && !f.Blocks
	}
	c.Findings = more
	w.advance(time.Minute)
	path, _ := w.card(c, spec, w.now())
	return lastSegment(path)
}

// byRules has the desk lock what auto's rules lock now, and says how much
// that was.
func (w *world) byRules() int {
	w.t.Helper()
	n, err := w.desk.LockByRules(context.Background(), "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

// auto is a task of problem auto in the status feed, and its card in the
// lock queue.
func (w *world) auto(task string) (TaskStatus, QueueCard) {
	w.t.Helper()
	q, err := w.desk.Locks(context.Background(), as(w.url, asOlivia), "olivia", "auto")
	if err != nil || q.LockAfterAttacks != 2 {
		w.t.Fatalf("auto's queue: %+v, %v", q, err)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	if st.LockAfterAttacks != 2 {
		w.t.Fatalf("auto's status: %+v", st)
	}
	return taskIn(w.t, st, task), entry(q, task)
}

func (w *world) reviewOf(a Assistant) (Review, error) {
	return w.desk.ReviewNext(context.Background(), as(w.url, deskClaims), a, "auto")
}

// A task's tests are locked with nobody at the desk: a fake that gets past
// the first version sends it back to its writer, the second attack is the
// last, and what still gets past then goes along with the task.
func TestLockedByRules(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	r, err := w.reviewOf(codex)
	if err != nil || r.Spec != "one" || r.LockAfterAttacks != 2 || r.Round != 1 || r.Again != "" {
		t.Fatalf("the first review: %+v, %v", r, err)
	}
	if text := r.Render(); !strings.Contains(text, "\nLocks: no person locks these tests. The problem's rules do, once an attack finds nothing that gets past them, or after 2 attacks whatever still does. This is attack 1, and it counts once 3 new fakes ran\n") ||
		strings.Contains(text, "Why another attack") {
		t.Fatalf("the first review says\n%s", text)
	}

	w.tries(codex, "one", "stub", "constant", "special")
	if ts, e := w.auto("a1"); w.byRules() != 0 || e.State != CardUnchecked || e.Rules != "" || len(ts.Attention) != 0 {
		t.Fatalf("while the checker checks: %+v, %+v", ts, e)
	}
	one := w.checked("a1", "one", map[string]string{"stub": "passes", "special": "passes"})
	ts, e := w.auto("a1")
	if w.byRules() != 0 || e.State != CardBlocked || e.Rules != RulesRewrite || e.Round != 1 || ts.State != StateNoLock {
		t.Fatalf("after the first attack: %+v, %+v", ts, e)
	}
	if want := (Attention{Reason: NeedsSpec, Turn: TurnWriter,
		Detail: "2 wrong fixes get past the tests of its newest spec, one: stub, special. It has had 1 of the 2 attacks after which the problem's rules lock whatever still gets past.",
		Fix:    "Publish a version whose tests catch them. The patches: flyerbase desk card -card " + one + " -fakes DIR"}); len(ts.Attention) != 1 || !sameJSON(ts.Attention[0], want) {
		t.Fatalf("a1 needs %+v, want %+v", ts.Attention, want)
	}
	if _, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) {
		t.Fatalf("a version that its writer has to change is up for an attack: %v", err)
	}

	w.draft("a1", "two")
	if r, err := w.reviewOf(codex); err != nil || r.Spec != "two" || r.Round != 2 || len(r.Earlier) != 2 {
		t.Fatalf("the second review: %+v, %v", r, err)
	}
	rec := w.tries(codex, "two", "fresh", "newer", "newest")
	two := w.checked("a1", "two", map[string]string{"newer": "passes"})
	if ts, e := w.auto("a1"); e.State != CardBlocked || e.Rules != RulesLock || e.Round != 2 || len(ts.Attention) != 0 {
		t.Fatalf("after the last attack: %+v, %+v", ts, e)
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	doc, err := w.desk.Data.Get(ctx, "locks/"+two+"-rules")
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "locks", doc.Data)
	const why = "The problem's rules lock a task's tests after 2 attacks, whatever still gets past them."
	if l := doc.Data; l["by"] != nil || l["spec"] != "two" || l["attacks"] != 2.0 || l["why"] != why || !slices.Equal(strs(l, "accepted"), []string{sum(patchOf("newer"))}) {
		t.Fatalf("the lock: %+v", l)
	}
	if n := w.byRules(); n != 0 {
		t.Fatalf("then they locked %d more", n)
	}

	ts, e = w.auto("a1")
	gap := Gap{Why: why, Card: two, Fakes: []PassingFake{{Name: "newer", Attack: rec.ID, Patch: sum(patchOf("newer"))}}}
	if ts.State != StateOpen || ts.LockedAfterAttacks != 2 || ts.Gap == nil || !sameJSON(ts.Gap, gap) || len(ts.Attention) != 0 || e.Task != "" {
		t.Fatalf("once it is locked: %+v with %+v, %+v", ts, ts.Gap, e)
	}
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	if f, _ := w.live("auto"); f.Tasks["a1"].State != StateOpen || !sameJSON(f.Tasks["a1"].By, Mover{Holder: MovedByRules}) {
		t.Fatalf("the live feed says %s", mustJSON(t, f.Tasks["a1"]))
	}

	if l, err := w.desk.Next(ctx, alice, "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	b, err := w.desk.Brief(ctx, as(w.url, asAlice), "auto", "a1")
	if err != nil {
		t.Fatal(err)
	}
	text := b.Render()
	for _, want := range []string{", locked by the problem's rules after 2 attacks\n", "\nKnown gap: the locked tests let wrong fixes through: newer. Get right what they get wrong, since",
		"\nWrong fix newer (special-case), which passes the locked tests:\n" + patchOf("newer")} {
		if !strings.Contains(text, want) {
			t.Errorf("the brief lacks %q:\n%s", want, text)
		}
	}
	// Whoever can't read the card still learns that there are some.
	c := as(w.url, asAlice)
	c.HTTP = &http.Client{Transport: &tap{refuse: func(r *http.Request, _ []byte) bool { return strings.Contains(r.URL.Path, "/cards/") }, answer: http.StatusForbidden}}
	if b, err := w.desk.Brief(ctx, c, "auto", "a1"); err != nil || !strings.Contains(b.Render(), "\nKnown gap: the locked tests let some wrong fixes through. Do what the objective asks for, and not only what the tests check") {
		t.Errorf("without its card: %v\n%s", err, b.Render())
	}
}

// Tests that catch every fake of an attack are locked after it, and nothing
// is known to get past them.
func TestLockedByRulesAtOnce(t *testing.T) {
	w := autoWorld(t)
	w.draft("a1", "one")
	w.draft("a2", "other")
	w.tries(codex, "one", "stub", "constant", "special")
	card := w.checked("a1", "one", nil)
	if ts, e := w.auto("a1"); e.State != CardReady || e.Rules != RulesLock || e.Round != 1 || len(ts.Attention) != 0 {
		t.Fatalf("%+v, %+v", ts, e)
	}
	if v, err := w.desk.Card(context.Background(), as(w.url, asOlivia), "olivia", card); err != nil || v.Rules != RulesLock || v.Round != 1 {
		t.Fatalf("its card: %+v, %v", v, err)
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	doc, err := w.desk.Data.Get(context.Background(), "locks/"+card+"-rules")
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "locks", doc.Data)
	if l := doc.Data; l["attacks"] != 1.0 || l["accepted"] != nil || l["why"] != nil {
		t.Fatalf("the lock: %+v", l)
	}
	ts, _ := w.auto("a1")
	if ts.State != StateOpen || ts.LockedAfterAttacks != 1 || ts.Gap != nil {
		t.Fatalf("%+v", ts)
	}
	b, err := w.desk.Brief(context.Background(), as(w.url, asAlice), "auto", "a1")
	if text := b.Render(); err != nil || !strings.Contains(text, ", locked by the problem's rules after an attack\n") || strings.Contains(text, "Known gap") {
		t.Fatalf("the brief: %v\n%s", err, text)
	}
	if v, err := w.desk.Card(context.Background(), as(w.url, asOlivia), "olivia", card); err != nil || v.State != CardLocked || v.Rules != "" || v.Round != 0 {
		t.Fatalf("its card once it is locked: %+v, %v", v, err)
	}
}

// What the rules make of a card, by what its attacks were worth.
func TestRuling(t *testing.T) {
	unknown := Assistant{Agent: "client:mystery:bob", Person: "bob", Model: "model-7"}
	claude := "writer-claude-2"
	three := []attack{{codex, "a b c"}}
	past := []attack{{codex, "a! b c"}}
	for _, c := range []struct {
		name     string
		versions []version // oldest first
		say      string
		round    int
		lacks    string
	}{
		{"nobody attacked it", []version{{model: claude}}, "", 0, ""},
		{"an attack finds nothing", []version{{model: claude, attacks: three}}, RulesLock, 1, ""},
		{"a fake gets past the first version", []version{{model: claude, attacks: past}}, RulesRewrite, 1, ""},
		{"and one past the second", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d e f!"}}}}, RulesLock, 2, ""},
		{"nothing gets past the second", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "a d e f"}}}}, RulesLock, 2, ""},
		{"two fakes ran", []version{{model: claude, attacks: []attack{{codex, "a b c? d?"}}}}, RulesAttack, 0, "it takes 3 new fakes that run, and only 2 of its did"},
		{"none ran", []version{{model: claude, attacks: []attack{{codex, "a? b? c?"}}}}, RulesAttack, 0, "it takes 3 new fakes that run, and none of its did"},
		{"two ran, and one got past", []version{{model: claude, attacks: []attack{{codex, "a! b"}}}}, RulesRewrite, 0, ""},
		{"two of the same change", []version{{model: claude, attacks: []attack{{codex, "a b x=a"}}}}, RulesAttack, 0, "only 2 of its did"},
		{"the first version's fakes again", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "a b c d e"}}}}, RulesAttack, 1, "only 2 of its did"},
		{"one that didn't run on the first version", []version{{model: claude, attacks: []attack{{codex, "a! b? c"}}}, {model: claude, attacks: []attack{{codex, "a b d e"}}}}, RulesAttack, 0, "only 2 of its did"},
		{"two assistants together", []version{{model: claude, attacks: []attack{{codex, "a b"}, {alicesAssistant, "c d"}}}}, RulesLock, 1, ""},
		{"the attacker's family isn't known", []version{{model: claude, attacks: []attack{{unknown, "a b c"}}}}, RulesAttack, 0, "none of its did"},
		{"one is known, and the other not", []version{{model: claude, attacks: []attack{{unknown, "a b c"}, {codex, "d e"}}}}, RulesAttack, 0, "only 2 of its did"},
		{"the writer's family isn't known", []version{{model: "planner-1", attacks: three}}, RulesRewrite, 0, ""},
		{"a person wrote it", []version{{attacks: three}}, RulesLock, 1, ""},
		{"something else blocks it too", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, finding: problems.FindFlaky}}, RulesRewrite, 2, ""},
		{"nothing but something else", []version{{model: claude, attacks: three, finding: problems.FindPassesOnBase}}, RulesRewrite, 1, ""},
		{"a version after a locked one starts anew", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, locked: true},
			{model: claude, attacks: []attack{{codex, "g! h i"}}}}, RulesRewrite, 1, ""},
		{"one that mends a locked one has the last attack ahead of it", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, locked: true, wrong: true},
			{model: claude}}, "", 1, ""},
		{"and is locked after that", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, locked: true, wrong: true},
			{model: claude, attacks: []attack{{codex, "g! h i"}}}}, RulesLock, 2, ""},
		{"it needs an attack that counts", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, locked: true, wrong: true},
			{model: claude, attacks: []attack{{codex, "d e g! h"}}}}, RulesRewrite, 1, ""},
		{"one that mends tests that were locked at once", []version{{model: claude, attacks: three, locked: true, wrong: true}, {model: claude, attacks: []attack{{codex, "d! e f"}}}}, RulesLock, 2, ""},
		{"a mended one that somebody called wrong again", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d! e f"}}, locked: true, wrong: true},
			{model: claude, attacks: []attack{{codex, "g! h i"}}, locked: true, wrong: true}, {model: claude, attacks: []attack{{codex, "j! k l"}}}}, RulesLock, 2, ""},
		{"a person locked one that nobody had attacked", []version{{model: claude, locked: true, wrong: true}, {model: claude, attacks: past}}, RulesRewrite, 1, ""},
		{"only the version before was wrong", []version{{model: claude, attacks: three, locked: true, wrong: true}, {model: claude, attacks: []attack{{codex, "d e f"}}, locked: true},
			{model: claude, attacks: []attack{{codex, "g! h i"}}}}, RulesRewrite, 1, ""},
		{"one in between that nobody attacked", []version{{model: claude, attacks: past}, {model: claude}, {model: claude, attacks: []attack{{codex, "d! e f"}}}}, RulesLock, 2, ""},
		{"it brings another Go test", []version{{model: claude, attacks: three, brings: "calc/more_test.go"}}, RulesLock, 1, ""},
		{"it brings what a test reads", []version{{model: claude, attacks: three, brings: "calc/testdata/in.json"}}, RulesLock, 1, ""},
		{"it brings a program", []version{{model: claude, attacks: three, brings: "calc/helper.go"}}, RulesRewrite, 1, ""},
		{"it brings a script, after the last attack", []version{{model: claude, attacks: past}, {model: claude, attacks: []attack{{codex, "d e f!"}}, brings: "hack/run.sh"}}, RulesRewrite, 2, ""},
		{"it brings one that nobody attacked yet", []version{{model: claude, brings: "hack/run.sh"}}, "", 0, ""},
		{"the desk can't read it", []version{{model: claude, attacks: three, brings: "../up.sh"}}, "", 1, ""},
	} {
		b, spec := boardOf(t, c.versions)
		r := b.ruling(spec)
		if r.say != c.say || r.round != c.round {
			t.Errorf("%s: %q after %d attacks, want %q after %d", c.name, r.say, r.round, c.say, c.round)
		}
		if got := b.lacks(r.card); c.lacks != "" && !strings.Contains(got, c.lacks) {
			t.Errorf("%s: it says %q, want %q", c.name, got, c.lacks)
		}
		if newest := c.versions[len(c.versions)-1]; b.enoughBefore(spec) && c.say != RulesRewrite && strings.Contains(fmt.Sprint(newest.attacks), "!") {
			t.Errorf("%s: the checker is told that one fake is enough", c.name)
		}
	}
}

// attack is one on a version of a task's tests: who made it, and its fakes. A
// fake's name ends in what became of it: ! passes, ? didn't run, and the tests caught
// any other.
type attack struct {
	by    Assistant
	fakes string
}

// version is one of a task's tests, with a card if something was tried on it.
type version struct {
	model   string
	attacks []attack
	earlier string // the fakes of an earlier version's attacks that its card has
	finding string // one that blocks the lock and isn't a fake
	without bool   // the packages' other tests, on its card
	brings  string // a locked file besides its test
	locked  bool
	wrong   bool // an agent that had it called it so
}

// boardOf is the board of a problem whose rules lock a task's tests after two attacks at
// most, with some versions of those, oldest first. It returns the newest one too.
func boardOf(t *testing.T, versions []version) (*board, dataapi.Doc) {
	t.Helper()
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	record := func(a Assistant, spec, writerModel string) problems.AttackRecord {
		return problems.AttackRecord{ID: spec + "-" + a.Agent, Hash: sum(spec + a.Agent), Assistant: a.Agent, Model: a.Model, WriterModel: writerModel}
	}
	b := &board{newest: map[string]dataapi.Doc{}, specs: map[string]dataapi.Doc{}, cards: map[string][]card{},
		locked: map[string][]string{}, attacks: map[string][]dataapi.Doc{}, lockAfter: 2}
	var spec dataapi.Doc
	for i, v := range versions {
		id := fmt.Sprintf("v%d", i+1)
		at := start.Add(time.Duration(i) * time.Hour)
		text := specBody("auto", "a1")
		if v.brings != "" {
			text = bringing(text, v.brings)
		}
		spec = dataapi.Doc{Path: "specs/" + id, CreateTime: &at, Data: map[string]any{"task": "a1", "model": v.model, "body": text, "hash": "hash of " + id}}
		b.specs[id] = spec
		if v.locked {
			b.locked[id] = []string{""}
		}
		if v.wrong {
			b.calledWrong([]Release{{SpecHash: "hash of " + id, Why: WhySpecSeemsWrong}})
		}
		if len(v.attacks) == 0 && v.earlier == "" && v.finding == "" {
			continue
		}
		body := testCard("auto", "a1", id, true, problems.RiskLow)
		tried := func(fakes, attack string) {
			for _, f := range strings.Fields(fakes) {
				name, of, _ := strings.Cut(strings.TrimRight(f, "!?"), "=")
				fc := problems.FakeCheck{Name: name, Attack: attack, Patch: sum(f), ChangeID: sum(firstNonEmpty(of, name))}
				switch f[len(f)-1] {
				case '!':
					body.Lockable = false
					body.Findings = append(body.Findings, problems.Finding{Kind: problems.FindFakePasses, Blocks: true, Subject: name})
				case '?':
					fc.Untested, fc.Gate = true, problems.GateApply
				default:
					fc.Caught, fc.Gate = true, problems.GateMustPass
				}
				body.Fakes = append(body.Fakes, fc)
			}
		}
		tried(v.earlier, "v1-"+codex.Agent)
		for _, a := range v.attacks {
			rec := record(a.by, id, v.model)
			b.attacks[id] = append(b.attacks[id], dataapi.Doc{Path: "attacks/" + rec.ID, Data: map[string]any{"hash": rec.Hash, "assistant": a.by.Agent}})
			body.Assistants = append(body.Assistants, problems.AssistantCheck{Attack: rec.ID, Hash: rec.Hash, Agent: a.by.Agent, Model: a.by.Model,
				Family: problems.ModelFamily(a.by.Model), WriterModel: v.model, WriterFamily: problems.ModelFamily(v.model)})
			tried(a.fakes, rec.ID)
		}
		if v.finding != "" {
			body.Lockable = false
			body.Findings = append(body.Findings, problems.Finding{Kind: v.finding, Blocks: true})
		}
		if v.without {
			body.Lockable, body.Others = false, problems.OthersNever
		}
		path, data, err := CardDoc(body, id, at)
		if err != nil {
			t.Fatal(err)
		}
		back := map[string]any{}
		for k, x := range data {
			back[k] = x
		}
		cd, err := cardOf(dataapi.Doc{Path: path, CreateTime: &at, Data: back})
		if err != nil {
			t.Fatal(err)
		}
		b.cards[id] = []card{cd}
	}
	return b, spec
}

// An attack too few of whose fakes ran doesn't lock anything: the desk asks
// for another, says what was wrong with the last one, and takes it from the
// same agent too, up to three times.
func TestAttackAgain(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	attack := func(a Assistant, names ...string) (problems.AttackRecord, error) {
		return w.desk.Attack(ctx, as(w.url, bobsClaude), a, "auto", "one", attackWith(names...), 0)
	}
	w.draft("a1", "one")
	first := w.tries(codex, "one", "a", "b", "c")
	if _, err := w.reviewOf(alicesAssistant); !errors.Is(err, ErrNoReview) {
		t.Fatalf("before its card: %v", err)
	}
	if _, err := attack(codex, "d", "e", "f"); !errors.Is(err, ErrAttacked) {
		t.Fatalf("codex attacks again before it: %v", err)
	}
	card := w.checked("a1", "one", map[string]string{"b": "untested", "c": "untested"})
	if ts, e := w.auto("a1"); w.byRules() != 0 || e.State != CardReady || e.Rules != RulesAttack || e.Round != 0 || len(ts.Attention) != 0 {
		t.Fatalf("after an attack that doesn't count: %+v, %+v", ts, e)
	}

	r, err := w.reviewOf(codex)
	const again = "The problem's rules don't count the attack that it had: it takes 3 new fakes that run, and only 1 of its did. " +
		"Those that didn't run: b (apply: error: patch failed: calc/calc.go:3); c (apply: error: patch failed: calc/calc.go:3)"
	if err != nil || r.Spec != "one" || r.Round != 1 || r.Again != again || !strings.Contains(r.Render(), "\nWhy another attack: "+again+"\n") {
		t.Fatalf("codex's next review: %+v, %v", r, err)
	}
	// Nobody took it up in a while, so somebody has to send their agent.
	w.clock = w.logged("cards/" + card).Add(AttackWithin)
	w.desk.JoinURL = "https://desk.example/join.txt"
	ts, _ := w.auto("a1")
	if len(ts.Attention) != 1 || ts.Attention[0].Reason != NeedsAttack || ts.Attention[0].Tell != "Read https://desk.example/join.txt and work on problem auto." ||
		ts.Attention[0].Detail != "The attack on its newest spec, one, doesn't count for the problem's rules: it takes 3 new fakes that run, and only 1 of its did." ||
		!strings.HasPrefix(ts.Attention[0].Fix, "Have one of your agents attack the tests, on a model that isn't from Anthropic.") {
		t.Fatalf("a1 needs %+v", ts.Attention)
	}
	// One that attacks others comes to it, and one that has the tests is at it.
	w.desk.Visited(ctx, codex.caller(), "auto", Visit{Did: DidTakeTests, Task: "a2", Spec: "two"})
	if ts, _ := w.auto("a1"); len(ts.Attention) != 0 {
		t.Fatalf("while codex attacks another, a1 needs %+v", ts.Attention)
	}
	w.desk.Visited(ctx, codex.caller(), "auto", Visit{Did: DidTakeTests, Task: "a1", Spec: "one"})
	if ts, _ := w.auto("a1"); len(ts.Attention) != 0 {
		t.Fatalf("while codex attacks it, a1 needs %+v", ts.Attention)
	}

	if rec, err := attack(codex, "a", "b", "c"); err != nil || rec.ID != first.ID {
		t.Fatalf("the same attack again: %+v, %v", rec, err)
	}
	second, err := attack(codex, "a", "d", "e")
	if err != nil || second.ID != first.ID+"-2" {
		t.Fatalf("the second attack: %+v, %v", second, err)
	}
	// The endpoint notes it, so that others may have the tests again.
	w.desk.Visited(ctx, codex.caller(), "auto", Visit{Did: DidAttack, Task: "a1", Spec: "one"})
	w.waitFor(w.desk.Data, "attacks", "spec", "one", 2)
	w.checked("a1", "one", map[string]string{"b": "untested", "c": "untested", "e": "untested"})
	if _, e := w.auto("a1"); e.Rules != RulesAttack || e.Attacks != 2 {
		t.Fatalf("a and d ran: %+v", e)
	}
	third, err := attack(codex, "f")
	if err != nil || third.ID != first.ID+"-3" {
		t.Fatalf("the third attack: %+v, %v", third, err)
	}
	w.waitFor(w.desk.Data, "attacks", "spec", "one", 3)
	w.checked("a1", "one", map[string]string{"b": "untested", "c": "untested", "e": "untested", "f": "untested"})

	// It had its chances; another agent has its own.
	const enough = "you attacked it 3 times, and too few of your fakes ran"
	if _, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) || !strings.HasSuffix(err.Error(), enough) {
		t.Fatalf("codex asks once more: %v", err)
	}
	if _, err := attack(codex, "g", "h", "i"); !errors.Is(err, ErrNotAllowed) || !strings.HasSuffix(err.Error(), enough) {
		t.Fatalf("codex attacks once more: %v", err)
	}
	at := w.clock
	w.clock = w.logged("cards/" + w.newestCard("one")).Add(AttackWithin)
	w.desk.Visited(ctx, codex.caller(), "auto", Visit{Did: DidTakeTests, Task: "a2", Spec: "two"})
	if ts, _ := w.auto("a1"); reasons(ts) != NeedsAttack {
		t.Fatalf("while only codex is there, a1 needs %+v", ts.Attention)
	}
	w.clock = at
	if r, err := w.reviewOf(alicesAssistant); err != nil || r.Spec != "one" {
		t.Fatalf("alice's agent: %+v, %v", r, err)
	}
	w.tries(alicesAssistant, "one", "a", "z")
	w.checked("a1", "one", map[string]string{"b": "untested", "c": "untested", "e": "untested", "f": "untested"})
	if _, e := w.auto("a1"); e.Rules != RulesLock || e.Round != 1 {
		t.Fatalf("a, d and z ran: %+v", e)
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	// The owner reads each assistant's record once, and a spec counts once.
	v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", w.newestCard("one"))
	if err != nil || len(v.Records) != 2 || v.Records[0].Agent != codex.Agent && v.Records[1].Agent != codex.Agent || v.Records[0].Specs != 1 || v.Records[1].Specs != 1 {
		t.Fatalf("the records on its card: %+v, %v", v.Records, err)
	}
}

// newestCard is the id of the newest card on a spec.
func (w *world) newestCard(spec string) string {
	w.t.Helper()
	b, err := w.desk.board(context.Background(), problem{id: "auto"})
	if err != nil || len(b.cards[spec]) == 0 {
		w.t.Fatalf("the cards on %s: %v, %v", spec, b, err)
	}
	return b.cards[spec][0].id
}

// The rules have no use for an attack whose model they can't place, so the
// desk doesn't ask for one. Where nobody can say what the spec was written
// on, no attack would do.
func TestRulesKnowTheModels(t *testing.T) {
	w := autoWorld(t)
	w.draft("a1", "one")
	mystery := Assistant{Agent: "client:mystery:bob", Person: "bob", Model: "model-7"}
	const yours = "this problem's rules only count an attack from a model whose family they know, and yours (model-7) names none"
	if _, err := w.reviewOf(mystery); !errors.Is(err, ErrNoReview) || !strings.HasSuffix(err.Error(), yours) {
		t.Errorf("its review: %v", err)
	}
	if _, err := w.desk.Attack(context.Background(), as(w.url, bobsClaude), mystery, "auto", "one", attackWith("a", "b", "c"), 0); !errors.Is(err, ErrNotAllowed) || !strings.HasSuffix(err.Error(), yours) {
		t.Errorf("its attack: %v", err)
	}
	// Where people lock, it is as good as any.
	w2 := attackWorld(t)
	if _, err := w2.review(mystery); err != nil {
		t.Errorf("on p1, whose specs people lock: %v", err)
	}

	w.draftAs(house, "a2", "other")
	w.tries(codex, "other", "a", "b", "c")
	card := w.checked("a2", "other", nil)
	ts, e := w.auto("a2")
	if e.State != CardReady || e.Rules != RulesRewrite || w.byRules() != 0 || len(ts.Attention) != 1 || ts.Attention[0].Reason != NeedsSpec ||
		!strings.Contains(ts.Attention[0].Detail, "its writer's model, house-1, names no family that they know") {
		t.Fatalf("%+v, %+v", ts, e)
	}
	// A person can lock it, as any other.
	if _, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: e.Hash}}, ""); err != nil {
		t.Fatal(err)
	}
	if ts, _ := w.auto("a2"); ts.State != StateOpen || ts.LockedAfterAttacks != 0 {
		t.Fatalf("locked by a person: %+v", ts)
	}
}

// A card that finds something else than a fake goes back to the writer with
// what it found, however many attacks the tests have had.
func TestRulesNeverLockABrokenSpec(t *testing.T) {
	w := autoWorld(t)
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", map[string]string{"a": "passes"})
	w.draft("a1", "two")
	w.tries(codex, "two", "d", "e", "f")
	w.checked("a1", "two", map[string]string{"d": "passes"}, problems.Finding{Kind: problems.FindFlaky, Blocks: true, Subject: "TestDouble", Detail: "TestDouble passed once and failed twice."})
	ts, e := w.auto("a1")
	if e.Rules != RulesRewrite || e.Round != 2 || w.byRules() != 0 || len(ts.Attention) != 1 || ts.Attention[0].Reason != NeedsSpec ||
		ts.Attention[0].Detail != "The card on its newest spec, two, blocks locking: flaky: TestDouble passed once and failed twice." {
		t.Fatalf("%+v, %+v", ts, e)
	}
}

// What got past one version of the tests is tried on the next, though nobody
// attacks that with it again. The rules make nothing of a card that doesn't
// say what became of it, and know of it when they lock the tests all the same.
func TestRulesTryEarlierFakes(t *testing.T) {
	w := autoWorld(t)
	w.draft("a1", "one")
	first := w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", map[string]string{"a": "passes"})
	w.draft("a1", "two")
	second := w.tries(codex, "two", "d", "e", "f")

	c := covering(testCard("auto", "a1", specBody("auto", "a1")+"# two\n", true, problems.RiskLow), second)
	c.Assistants[0].Family = "openai"
	for _, n := range []string{"d", "e", "f"} {
		c.Fakes = append(c.Fakes, problems.FakeCheck{Name: n, Attack: second.ID, Patch: sum(patchOf(n)), Caught: true, Gate: problems.GateMustPass})
	}
	w.advance(time.Minute)
	w.card(c, "two", w.now())
	if ts, e := w.auto("a1"); w.byRules() != 0 || e.State != CardUnchecked || e.Rules != "" || len(ts.Attention) != 0 {
		t.Fatalf("a card that says nothing of a: %+v, %+v", ts, e)
	}

	two := w.checked("a1", "two", map[string]string{"a": "passes"}) // so it still waited for one
	if _, e := w.auto("a1"); e.State != CardBlocked || e.Rules != RulesLock || !slices.Equal(e.Earlier, []EarlierFake{{"a", "one", EarlierPasses}}) {
		t.Fatalf("a card that says it still gets past: %+v", e)
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if ts, _ := w.auto("a1"); ts.Gap == nil || ts.Gap.Card != two || !slices.Equal(ts.Gap.Fakes, []PassingFake{{Name: "a", Attack: first.ID, Patch: sum(patchOf("a"))}}) {
		t.Fatalf("once it is locked: %+v", ts.Gap)
	}
	b, err := w.desk.Brief(context.Background(), as(w.url, asAlice), "auto", "a1")
	if err != nil || !strings.Contains(b.Render(), "\nWrong fix a (special-case), which passes the locked tests:\n"+patchOf("a")) {
		t.Fatalf("its brief: %v\n%s", err, b.Render())
	}
}

// A new version takes a locked one's place only while nobody works on that,
// and while no work on it waits for its check or its merge. Until then the
// queue doesn't say that it will.
func TestRulesWaitForTheTask(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	l, err := w.desk.Next(ctx, alice, "auto")
	if err != nil {
		t.Fatal(err)
	}
	w.draft("a1", "two")
	w.tries(codex, "two", "d", "e", "f")
	two := w.checked("a1", "two", nil)
	stands := func(state string, locks int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if ts, _ := w.auto("a1"); ts.State == state {
				break
			}
			if time.Now().After(deadline) {
				ts, _ := w.auto("a1")
				t.Fatalf("a1 is %+v, want it %s", ts, state)
			}
		}
		says := ""
		if locks > 0 {
			says = RulesLock
		}
		_, e := w.auto("a1")
		if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", two); err != nil || v.Rules != says || v.Round != 1 || e.Card != two || e.Rules != says || e.Round != 1 {
			t.Fatalf("while a1 is %s: %v, %+v, %+v", state, err, v.QueueCard, e)
		}
		if n := w.byRules(); n != locks {
			t.Fatalf("while a1 is %s the rules lock %d specs, want %d", state, n, locks)
		}
	}
	stands(StateLeased, 0)
	id := w.handIn(asAlice, alice, l, pubRepo+"/pull/7")
	stands(StateChecking, 0)
	w.verdict(l, id, "pass")
	stands(StateVerified, 0)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "auto", id, "it only suits the tests"); err != nil {
		t.Fatal(err)
	}
	stands(StateOpen, 1)
	if ts, _ := w.auto("a1"); ts.Spec != "two" || ts.State != StateOpen {
		t.Fatalf("then a1 is %+v", ts)
	}
	// A task that is done takes no more.
	w.draft("a2", "other")
	w.tries(codex, "other", "a", "b", "c")
	other := w.checked("a2", "other", nil)
	w.write(olivia, update("tasks/a2", map[string]any{"status": "closed"}))
	if n := w.byRules(); n != 0 {
		t.Fatalf("the rules locked %d specs of a closed task", n)
	}
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", other); err != nil || v.State != CardReady || v.Rules != "" || v.Round != 0 {
		t.Fatalf("the card on a closed task's tests: %+v, %v", v.QueueCard, err)
	}
}

// An agent that had a task finds that its locked tests are wrong. The version that
// mends them goes on with the attacks that those had: it needs the last one again,
// and the rules lock it then, whatever still gets past.
func TestRulesGoOnWithMendedTests(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	attacked := func(id string, fakes ...string) string {
		t.Helper()
		w.draft("a1", id)
		w.tries(codex, id, fakes...)
		return w.checked("a1", id, map[string]string{fakes[0]: "passes"})
	}
	hadSoFar := func(want string) {
		t.Helper()
		b, err := w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a1")
		if text := b.Render(); err != nil || !strings.Contains(text, "whatever still does. They have had "+want+" so far\n") {
			t.Fatalf("whoever writes the next version should read that they have had %s: %v\n%s", want, err, text)
		}
	}
	attacked("one", "a", "b", "c")
	hadSoFar("1")
	attacked("two", "d", "e", "f")
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	hadSoFar("none") // while nobody calls it wrong, the next one starts anew

	takes := func() Lease {
		t.Helper()
		l, err := w.desk.Next(ctx, alice, "auto")
		if err != nil || l.Task != "a1" {
			t.Fatalf("alice gets %+v, %v", l, err)
		}
		return l
	}
	takes()
	w.returns(alice, "a1", WhyOutOfTime, "")
	hadSoFar("none")
	takes()
	w.returns(alice, "a1", WhySpecSeemsWrong, "It races with its own server.")
	hadSoFar("1")
	w.draft("a1", "three")
	if r, err := w.reviewOf(codex); err != nil || r.Spec != "three" || r.LockAfterAttacks != 2 || r.Round != 2 {
		t.Fatalf("the review of the mended version: %+v, %v", r, err)
	}
	if n := w.byRules(); n != 0 {
		t.Fatalf("before anyone attacks it, the rules locked %d specs", n)
	}
	w.tries(codex, "three", "g", "h", "i")
	three := w.checked("a1", "three", map[string]string{"d": "passes", "g": "passes"})
	if ts, e := w.auto("a1"); e.Rules != RulesLock || e.Round != 2 || len(ts.Attention) != 0 {
		t.Fatalf("after its attack: %+v, %+v", ts, e)
	}
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	doc, err := w.desk.Data.Get(ctx, "locks/"+three+"-rules")
	if err != nil {
		t.Fatal(err)
	}
	accepted := []string{sum(patchOf("d")), sum(patchOf("g"))}
	slices.Sort(accepted)
	if got := strs(doc.Data, "accepted"); doc.Data["spec"] != "three" || doc.Data["attacks"] != 2.0 || !slices.Equal(slices.Sorted(slices.Values(got)), accepted) {
		t.Fatalf("the lock: %+v", doc.Data)
	}
	if ts, _ := w.auto("a1"); ts.State != StateOpen || ts.Spec != "three" || ts.LockedAfterAttacks != 2 || ts.Gap == nil || len(ts.Gap.Fakes) != 2 {
		t.Fatalf("once it is locked: %+v", ts)
	}
	if l := takes(); l.SpecHash != doc.Data["specHash"] {
		t.Fatalf("then alice gets %+v", l)
	}
}

// Two of the desk's replicas may lock at once, and so may a person. Each
// spec has one lock by the rules.
func TestLockByRulesAtOnce(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil)
	p, err := w.desk.problem(ctx, "auto")
	if err != nil {
		t.Fatal(err)
	}
	b, err := w.desk.board(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	r := b.ruling(b.specs["one"])
	for range 2 {
		if err := w.desk.lockAs(ctx, p, r); err != nil {
			t.Fatal(err)
		}
	}
	w.waitFor(w.desk.Data, "locks", "spec", "one", 1)

	// The rules in examples/problems have the last word: on a problem that
	// people lock, the desk may not.
	w.spec("p1", "t2", "s-t2b", specBody("p1", "t2")+"# v2\n")
	path, data := w.card(testCard("p1", "t2", specBody("p1", "t2")+"# v2\n", true, problems.RiskLow), "s-t2b", w.now())
	c, err := cardOf(dataapi.Doc{Path: path, Data: map[string]any{"problem": "p1", "task": "t2", "spec": "s-t2b", "specHash": data["specHash"],
		"hash": data["hash"], "risk": "low", "lockable": true, "testFiles": data["testFiles"], "body": data["body"]}})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.desk.lockAs(ctx, problem{id: "p1", lockAfter: 1}, ruling{say: RulesLock, round: 1, card: c}); status(err) != http.StatusForbidden {
		t.Fatalf("a lock by the rules on p1: %v", err)
	}
}

// The desk's timer locks what any problem's rules lock. One problem it
// can't look at doesn't hold up the others.
func TestLockAll(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.write(olivia, create("problems/bad", map[string]any{"owner": "olivia", "title": "Out of order", "members": []any{}, "lockers": []any{"olivia"}, "houseAgents": []any{}, "lockAfterAttacks": 1}))
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil)
	seen := &tap{refuse: func(_ *http.Request, body []byte) bool {
		return strings.Contains(string(body), `"value":"bad"`) && strings.Contains(string(body), `"collection":"tasks"`)
	}}
	n, err := w.through(seen).LockAll(ctx)
	if n != 1 || status(err) != http.StatusServiceUnavailable || !strings.HasPrefix(err.Error(), "problem bad: ") {
		t.Fatalf("%d locked, %v", n, err)
	}
	// Problems that people lock cost it no look at their boards.
	for _, s := range seen.sent {
		if strings.Contains(s, "p1") || strings.Contains(s, "pub") {
			t.Errorf("it asked for %s", s)
		}
	}
	if n, err := w.desk.LockAll(ctx); n != 0 || err != nil {
		t.Fatalf("then %d locked, %v", n, err)
	}
	down := w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		return strings.Contains(string(body), `"collection":"problems"`)
	}})
	if n, err := down.LockAll(ctx); n != 0 || status(err) != http.StatusServiceUnavailable {
		t.Fatalf("with no list of problems: %d, %v", n, err)
	}
	if n, err := w.desk.LockByRules(ctx, "nope"); n != 0 || !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("a problem that isn't there: %d, %v", n, err)
	}
	if n, err := w.desk.LockByRules(ctx, "p1"); n != 0 || err != nil {
		t.Fatalf("a problem that people lock: %d, %v", n, err)
	}
}

// A task that is given back goes out again with the version that was
// waiting for it.
func TestTrackerLocks(t *testing.T) {
	w := autoWorld(t)
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil)
	tr := NewTracker(w.desk)
	go tr.Run(t.Context())
	open := func(spec string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			ts, _ := w.auto("a1")
			if f, _ := w.live("auto"); ts.State == StateOpen && ts.Spec == spec && f.Tasks["a1"].State == StateOpen && sameJSON(f.Tasks["a1"].By, Mover{Holder: MovedByRules}) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("a1 is %+v, want it open with %s", ts, spec)
			}
		}
	}
	w.desk.moved("auto")
	open("one")
	if _, err := w.desk.Next(t.Context(), alice, "auto"); err != nil {
		t.Fatal(err)
	}
	w.draft("a1", "two")
	w.tries(codex, "two", "d", "e", "f")
	w.checked("a1", "two", nil)
	if _, err := w.desk.Release(t.Context(), alice, "a1", WhySpecSeemsWrong, "it contradicts itself", 0); err != nil {
		t.Fatal(err)
	}
	open("two")
}

// What the rules lock is on nobody's record as a locker, and not on that of
// a guest, who is nobody.
func TestRulesHaveNoRecord(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/auto", map[string]any{"visibility": "public"}))
	w.draft("a1", "one")
	w.tries(codex, "one", "a", "b", "c")
	w.checked("a1", "one", nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	for _, person := range []string{"", "olivia"} {
		c := Client{URL: w.url}
		if person != "" {
			c = as(w.url, caller.Claims{Sub: person})
		}
		if q, err := w.desk.Locks(ctx, c, person, "auto"); err != nil || q.YourLocks != nil {
			t.Errorf("%q's record: %+v, %v", person, q.YourLocks, err)
		}
	}
}

// Nobody has to be able to lock a spec where the rules do.
func TestPublishWhereRulesLock(t *testing.T) {
	w := autoWorld(t)
	files := map[string]string{"tests/double_test.go": lockedTest}
	if p, err := w.desk.Publish(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, PublishIn{Problem: "auto", Spec: specBody("auto", "a1"), Files: files}); err != nil || !p.New {
		t.Fatalf("its only locker writes a spec: %+v, %v", p, err)
	}
	if _, err := w.desk.Publish(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, PublishIn{Problem: "p1", Spec: specBody("p1", "t2") + "# v2\n", Files: files}); !errors.Is(err, ErrNobodyLocks) {
		t.Fatalf("where people lock: %v", err)
	}

	files["tests/more"] = lockedTest
	publish := func(problem, task, brings string) error {
		_, err := w.desk.Publish(context.Background(), as(w.url, writer), Caller{Agent: "writer", Model: writer.AgentRev}, PublishIn{Problem: problem, Spec: bringing(specBody(problem, task), brings), Files: files})
		return err
	}
	if err := publish("auto", "a2", "hack/run.sh"); !errors.Is(err, ErrRulesDont) || err.Error() != "the rules wouldn't lock it: problem auto's rules lock test files (*_test.go, or *.test.ts and its like) and what is in a testdata directory, and nothing else, and this version also brings hack/run.sh; put what its tests need in a test file or under testdata/" {
		t.Errorf("a version with a script: %v", err)
	}
	if err := publish("auto", "a2", "calc/testdata/run.sh"); err != nil {
		t.Errorf("the same script under testdata: %v", err)
	}
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": []any{"house", "writer"}}))
	if err := publish("p1", "t2", "hack/run.sh"); err != nil {
		t.Errorf("the script on a problem whose specs people lock: %v", err)
	}
}

// The rules never lock a version that brings something else than tests, which
// the desk published before they locked the problem's specs. A person who has
// read it still can.
func TestRulesLockTestsOnly(t *testing.T) {
	w := autoWorld(t)
	w.put(writer, "a1", "one", bringing(specBody("auto", "a1"), "calc/helper.go"))
	w.tries(codex, "one", "a", "b", "c")
	card := w.checked("a1", "one", nil)
	ts, e := w.auto("a1")
	want := Attention{Reason: NeedsSpec, Turn: TurnWriter,
		Detail: "The problem's rules lock test files and what is in a testdata directory, and nothing else. Its newest spec, one, also brings calc/helper.go.",
		Fix:    "Publish a version with what the tests need in a test file or under testdata/, or have a locker who has read it all lock this one."}
	if w.byRules() != 0 || e.State != CardReady || e.Rules != RulesRewrite || ts.State != StateNoLock || len(ts.Attention) != 1 || !sameJSON(ts.Attention[0], want) {
		t.Fatalf("%+v, %+v", ts, e)
	}
	if _, err := w.reviewOf(alicesAssistant); !errors.Is(err, ErrNoReview) {
		t.Fatalf("it is up for another attack: %v", err)
	}
	if _, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: e.Hash}}, ""); err != nil {
		t.Fatal(err)
	}
	if ts, _ := w.auto("a1"); ts.State != StateOpen || len(ts.Attention) != 0 {
		t.Fatalf("locked by a person: %+v", ts)
	}
}
