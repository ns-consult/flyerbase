package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// The desk, and reviewer and critic, house agents that attack specs as
// lock assistants, on models of two families.
var (
	deskToken = caller.Claims{Sub: "flyerbase-desk", Kind: "workload", Roles: []string{"desk"}}
	reviewer  = caller.Claims{Sub: "reviewer", Kind: "agent", AgentRev: "gpt-5.1", Scope: "problems:read"}
	critic    = caller.Claims{Sub: "critic", Kind: "agent", AgentRev: "gemini-3-pro", Scope: "problems:read"}
)

// specs runs the spec checks for the cards and keeps each job; check,
// when set, runs in place of the local spec check, and during, when set,
// before either, with the check's context: a check whose context ended by
// then fails.
type specs struct {
	Local
	mu     sync.Mutex
	jobs   []SpecJob
	check  func(SpecJob) (*problems.Card, error)
	during func(context.Context, SpecJob)
}

func (s *specs) SpecCheck(ctx context.Context, j SpecJob) (*problems.Card, error) {
	s.mu.Lock()
	s.jobs = append(s.jobs, j)
	check, during := s.check, s.during
	s.mu.Unlock()
	if during != nil {
		if during(ctx, j); ctx.Err() != nil {
			return nil, errors.New("the check executor hung up")
		}
	}
	if check != nil {
		return check(j)
	}
	return s.Local.SpecCheck(ctx, j)
}

func (s *specs) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs)
}

// madeUp is the card a spec check of j would write if it found nothing,
// made up without running anything.
func madeUp(j SpecJob) *problems.Card {
	c := &problems.Card{Task: j.Spec.Metadata.Name, Problem: j.Spec.Spec.Problem, Lockable: true,
		Risk: problems.Risk{Level: problems.RiskLow}, Base: j.Base, Spec: problems.SpecDigest{SHA256: j.Spec.SHA256},
		AllowedPaths: j.Spec.Spec.AllowedPaths, Runs: problems.DefaultRuns}
	for _, f := range j.Spec.Spec.Tests.Files {
		c.Spec.Tests = append(c.Spec.Tests, problems.FileDigest{Path: f.Path, SHA256: f.SHA256})
	}
	for _, a := range j.Attacks {
		c.Assistants = append(c.Assistants, problems.AssistantCheck{Attack: a.ID, Hash: a.Hash, Agent: a.Assistant, Model: a.Model})
	}
	for _, f := range j.Fakes {
		c.Fakes = append(c.Fakes, problems.FakeCheck{Name: f.Name, Attack: f.Attack, Patch: sha(string(f.Patch)), Caught: true, Gate: problems.GateMustPass})
	}
	if a := j.Against; a != nil {
		c.Against = &problems.AgainstCheck{Handin: a.Name, Patch: sha(string(a.Patch)), Fails: true, Gate: problems.GateMustPass}
	}
	return c
}

// cardsWorld is newWorld with open task t2, whose spec s2 the house agent
// drafted and nobody has locked, and house agents reviewer and critic.
// The worker writes cards with specs, which runs them locally.
func cardsWorld(t *testing.T) (*world, *specs) {
	t.Helper()
	w := newWorld(t, nil)
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "problems/p1", UpdateMask: []string{"houseAgents"},
		Data: map[string]any{"houseAgents": []any{"house", "reviewer", "critic"}}})
	w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "Double, again", "contentHash": sha("t2"),
		"status": "open", "createdAt": w.stamp(5)}))
	w.spec("t2", "s2", specBody("t2", ""))
	s := &specs{Local: Local{Checker: problems.Checker{TempDir: t.TempDir()}}}
	w.worker.Specs = s
	return w, s
}

// patch is the diff that changes the base's calc/double.go to body.
func (w *world) patch(body string) string {
	w.t.Helper()
	writeFile(w.t, w.remote, "calc/double.go", body)
	d := git(w.t, w.remote, "diff")
	git(w.t, w.remote, "checkout", "-q", "--", "calc/double.go")
	return d + "\n"
}

// attack has who attack spec through the desk with fakes: versions of
// calc/double.go by name.
func (w *world) attack(who caller.Claims, spec string, fakes map[string]string) problems.AttackRecord {
	w.t.Helper()
	var atk problems.Attack
	for _, name := range slices.Sorted(maps.Keys(fakes)) {
		atk.Fakes = append(atk.Fakes, problems.AttackFake{Name: name, Kind: problems.FakeOther, Patch: w.patch(fakes[name])})
	}
	d := &desk.Desk{Data: as(w.url, deskToken), Now: w.now}
	rec, err := d.Attack(context.Background(), as(w.url, who), desk.Assistant{Agent: who.Sub, Model: who.AgentRev}, "p1", spec, atk, 0)
	if err != nil {
		w.t.Fatalf("%s attacks %s: %v", who.Sub, spec, err)
	}
	return rec
}

func (w *world) cards(want int) {
	w.t.Helper()
	n, err := w.worker.Cards(context.Background())
	if err != nil || n != want {
		w.t.Fatalf("Cards wrote %d cards, %v; want %d", n, err, want)
	}
}

// queued is task's entry in p1's lock queue, as olivia reads it.
func (w *world) queued(task string) desk.QueueCard {
	w.t.Helper()
	q, err := (&desk.Desk{Data: as(w.url, deskToken), Now: w.now}).Locks(context.Background(), as(w.url, olivia), "olivia", "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, c := range q.Cards {
		if c.Task == task {
			return c
		}
	}
	w.t.Fatalf("task %s isn't in the queue %+v", task, q.Cards)
	return desk.QueueCard{}
}

// cardsOn are the cards written for spec, by their bodies.
func (w *world) cardsOn(spec string) []problems.Card {
	w.t.Helper()
	docs, err := w.reader.Query(context.Background(), query.Query{Collection: "cards",
		Where: []query.Filter{{Field: "spec", Op: "==", Value: spec}}})
	if err != nil {
		w.t.Fatal(err)
	}
	var out []problems.Card
	for _, d := range docs {
		var c problems.Card
		if err := json.Unmarshal([]byte(str(d.Data, "body")), &c); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func attackIDs(c problems.Card) []string {
	var ids []string
	for _, a := range c.Assistants {
		ids = append(ids, a.Attack)
	}
	return ids
}

// Once a lock assistant has attacked a spec, the checker runs the spec
// check with the attack on the head of the branch and writes the card,
// which the queue then shows. A later attack gets a card with every
// attack, on the head the branch has moved to.
func TestCheckerWritesCards(t *testing.T) {
	w, s := cardsWorld(t)
	w.cards(0) // s2 waits for an attack, not a card
	if s.count() != 0 {
		t.Fatalf("%d spec checks before any attack", s.count())
	}
	a1 := w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	if e := w.queued("t2"); e.State != desk.CardUnchecked || e.Attacks != 1 {
		t.Fatalf("t2 before its card %+v", e)
	}
	w.cards(1)
	head := git(t, w.remote, "rev-parse", "main")
	j := s.jobs[0]
	if j.Base != head || j.Repo != w.worker.Repo.Dir || j.Spec.SHA256 != sha(specBody("t2", "")) || len(j.Attacks) != 1 || j.Attacks[0].ID != a1.ID {
		t.Fatalf("the spec check's job %+v", j)
	}
	e := w.queued("t2")
	if e.State != desk.CardReady || e.Attacks != 1 || !strings.HasPrefix(e.Card, "s2-") {
		t.Fatalf("t2 with its card %+v", e)
	}
	cs := w.cardsOn("s2")
	if len(cs) != 1 {
		t.Fatalf("%d cards on s2", len(cs))
	}
	c := cs[0]
	if c.Base != head || c.Task != "t2" || !c.Lockable || c.Runner.Kind != "local" || len(c.Fakes) != 1 || !c.Fakes[0].Caught ||
		c.Fakes[0].Attack != a1.ID || !slices.Equal(attackIDs(c), []string{a1.ID}) {
		t.Fatalf("s2's card %+v", c)
	}
	w.cards(0) // its card runs every attack
	if s.count() != 1 {
		t.Fatalf("%d spec checks, want 1", s.count())
	}
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}

	// The branch moves on, and critic finds a fake the tests let through:
	// the new card runs both attacks on the new head, and blocks the lock.
	writeFile(t, w.remote, "README.md", "calc\n")
	git(t, w.remote, "add", "-A")
	git(t, w.remote, "commit", "-q", "-m", "readme")
	head2 := git(t, w.remote, "rev-parse", "main")
	a2 := w.attack(critic, "s2", map[string]string{"inputs": fakeDouble})
	w.cards(1)
	e = w.queued("t2")
	if e.State != desk.CardBlocked || e.Attacks != 2 || e.Blocking == 0 {
		t.Fatalf("t2 after critic's attack %+v", e)
	}
	var newest problems.Card
	for _, c := range w.cardsOn("s2") {
		if c.Base == head2 {
			newest = c
		}
	}
	ids := []string{a1.ID, a2.ID}
	got := attackIDs(newest)
	slices.Sort(ids)
	slices.Sort(got)
	if newest.Lockable || !slices.Equal(got, ids) || len(newest.Fakes) != 2 ||
		!slices.ContainsFunc(newest.Findings, func(f problems.Finding) bool { return f.Kind == problems.FindFakePasses && f.Blocks }) {
		t.Fatalf("s2's card after critic's attack %+v", newest)
	}
	w.cards(0)
}

// Where a problem's work collects on a branch, its hand-ins are checked against
// that, and so are its specs, once the repository has it.
func TestCheckerWritesCardsOnTheBranch(t *testing.T) {
	w, s := cardsWorld(t)
	w.collects()
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.cards(1)
	git(t, w.remote, "checkout", "-q", "-b", "beta")
	change(t, w.remote, "calc/half.go", halfDouble)
	git(t, w.remote, "checkout", "-q", "main")
	w.attack(critic, "s2", map[string]string{"inputs": fakeDouble})
	w.cards(1)
	if got, want := []string{s.jobs[0].Base, s.jobs[1].Base}, strings.Fields(git(t, w.remote, "rev-parse", "main", "beta")); !slices.Equal(got, want) {
		t.Fatalf("checked on %v, want %v", got, want)
	}
	if j := s.jobs[1]; j.Repo != w.worker.Repo.Dir {
		t.Fatalf("in the mirror %s", j.Repo)
	}
}

// A fake that got past a version of a spec is on the card of each later one,
// whether or not somebody attacks that with it, and says whether the tests
// catch it by now.
func TestCardRunsEarlierFakes(t *testing.T) {
	w, s := cardsWorld(t)
	first := w.attack(critic, "s2", map[string]string{"inputs": fakeDouble, "plus-one": wrongDouble})
	w.cards(1)

	// The next version is no better, and its attacker doesn't say so.
	w.spec("t2", "s2b", specBody("t2", "")+"# the same tests\n")
	second := w.attack(reviewer, "s2b", map[string]string{"minus-one": strings.Replace(wrongDouble, "n + 1", "n - 1", 1)})
	s.check = func(j SpecJob) (*problems.Card, error) {
		c := madeUp(j)
		c.Fakes = nil
		return c, nil
	}
	w.cards(0) // the runner's card says nothing of it
	s.check = nil
	w.advance(2 * time.Hour)
	w.cards(1)
	if fs := s.jobs[len(s.jobs)-1].Fakes; len(fs) != 1 || fs[0].Label() != first.ID+"/inputs" || string(fs[0].Patch) != w.patch(fakeDouble) {
		t.Fatalf("the checker runs these besides the attack: %+v", fs)
	}
	c := w.cardsOn("s2b")[0]
	if len(c.Fakes) != 2 || c.Fakes[0].Attack != first.ID || c.Fakes[0].Caught || !c.Fakes[1].Caught || c.Lockable || !slices.Equal(attackIDs(c), []string{second.ID}) {
		t.Fatalf("the second version's card %+v", c)
	}
	if e := w.queued("t2"); e.State != desk.CardBlocked || !slices.Equal(e.Earlier, []desk.EarlierFake{{Name: "inputs", Spec: "s2", Now: desk.EarlierPasses}}) {
		t.Fatalf("t2 with it %+v", e)
	}

	// The one after that catches it. What its attacker sends as well runs once.
	strong := strings.Replace(lockedTest, "{2, 3}", "{2, 3, 1000}", 1)
	body := strings.Replace(specBody("t2", ""), sha(lockedTest), sha(strong), 1)
	w.specAs("t2", "s2c", sha(body), body, strong)
	third := w.attack(reviewer, "s2c", map[string]string{"again": fakeDouble, "plus-one": wrongDouble})
	w.cards(1)
	c = w.cardsOn("s2c")[0]
	if len(s.jobs[len(s.jobs)-1].Fakes) != 0 || len(c.Fakes) != 2 || c.Fakes[0].Attack != third.ID || !c.Lockable {
		t.Fatalf("the third version's card %+v", c)
	}
	if e := w.queued("t2"); e.State != desk.CardReady || !slices.Equal(e.Earlier, []desk.EarlierFake{{Name: "inputs", Spec: "s2b", Now: desk.EarlierCaught}}) {
		t.Fatalf("t2 with it %+v", e)
	}
	w.cards(0)
}

// Where a problem's rules send a version of the tests back to its writer once one fake gets
// past them, the runner hears that one is enough. Where a person locks them, and on the version
// that the rules lock with whatever still gets past it, each fake has to meet all tests.
func TestCardWriterSaysWhetherOneIsEnough(t *testing.T) {
	w, s := cardsWorld(t)
	fakes := func(comment string) map[string]string {
		out := map[string]string{"inputs": fakeDouble, "plus-one": wrongDouble, "minus-one": strings.Replace(wrongDouble, "n + 1", "n - 1", 1)}
		for name, body := range out {
			out[name] = body + "\n// " + comment + "\n"
		}
		return out
	}
	card := func(spec string, want bool) {
		t.Helper()
		w.cards(1)
		if got := s.jobs[len(s.jobs)-1].OneIsEnough; got != want || len(w.cardsOn(spec)) != 1 {
			t.Errorf("one fake is enough on %s: %v, want %v", spec, got, want)
		}
	}
	// The rules count an attack only where they know the family of the writer's model.
	writer := house
	writer.AgentRev = "claude-opus-5"
	version := func(id string) {
		t.Helper()
		body := specBody("t2", "") + "# " + id + "\n"
		w.write(writer, create("specs/"+id, map[string]any{"problem": "p1", "task": "t2", "hash": sha(body), "agent": "house", "model": writer.AgentRev,
			"body": body, "files": map[string]any{"tests/double_test.go": lockedTest}, "createdAt": w.stamp(6)}))
	}
	w.attack(critic, "s2", fakes("The first attack."))
	card("s2", false)

	w.write(olivia, update("problems/p1", map[string]any{"lockAfterAttacks": 1, "closeGaps": true}))
	version("s2b")
	w.attack(critic, "s2b", fakes("The second."))
	card("s2b", true)
	version("s2c")
	card("s2c", false)
}

// A card the runner made for another problem, task, spec or base, or that
// leaves out an attack or names one at another hash, is never written:
// the spec would wait for its card again. The checker refuses it itself,
// before the rules would.
func TestCardWriterDistrustsTheRunner(t *testing.T) {
	w, s := cardsWorld(t)
	var log strings.Builder
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	a1 := w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.attack(critic, "s2", map[string]string{"plus-one": wrongDouble})
	for _, c := range []struct {
		name string
		edit func(*problems.Card) *problems.Card
	}{
		{"no card", func(*problems.Card) *problems.Card { return nil }},
		{"another problem", func(c *problems.Card) *problems.Card { c.Problem = "p2"; return c }},
		{"another task", func(c *problems.Card) *problems.Card { c.Task = "t1"; return c }},
		{"another spec", func(c *problems.Card) *problems.Card { c.Spec.SHA256 = sha("another spec"); return c }},
		{"another base", func(c *problems.Card) *problems.Card { c.Base = strings.Repeat("0", 40); return c }},
		{"an attack left out", func(c *problems.Card) *problems.Card {
			c.Assistants = slices.DeleteFunc(c.Assistants, func(a problems.AssistantCheck) bool { return a.Attack == a1.ID })
			return c
		}},
		{"an attack at another hash", func(c *problems.Card) *problems.Card {
			for i := range c.Assistants {
				if c.Assistants[i].Attack == a1.ID {
					c.Assistants[i].Hash = sha("another attack")
				}
			}
			return c
		}},
	} {
		s.check = func(j SpecJob) (*problems.Card, error) { return c.edit(madeUp(j)), nil }
		w.advance(2 * time.Hour) // past any wait
		before := s.count()
		log.Reset()
		w.cards(0)
		if s.count() != before+1 {
			t.Fatalf("%s: the spec check didn't run", c.name)
		}
		if n := len(w.cardsOn("s2")); n != 0 {
			t.Fatalf("%s: %d cards written", c.name, n)
		}
		if !strings.Contains(log.String(), "card not written") || !strings.Contains(log.String(), "the runner") {
			t.Fatalf("%s: the checker didn't refuse the runner's card: %s", c.name, log.String())
		}
	}
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	w.advance(2 * time.Hour)
	w.cards(1)
}

// A spec whose check can't run waits a minute, then twice as long after
// each failure, as a hand-in does; one that doesn't load, or is another
// task's, gets no card and is never checked.
func TestCardWriterRetries(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	s.check = func(SpecJob) (*problems.Card, error) { return nil, errors.New("no sandbox became ready") }
	w.cards(0)
	w.cards(0)
	if n := s.count(); n != 1 {
		t.Fatalf("%d tries in the first minute", n)
	}
	w.advance(time.Minute)
	w.cards(0)
	w.advance(time.Minute)
	w.cards(0)
	if n := s.count(); n != 2 {
		t.Fatalf("%d tries in three minutes, want 2: the second wait is two minutes", n)
	}
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	w.advance(time.Minute)
	w.cards(1)
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}

	// Task t3's spec doesn't load, t4's is task t9's, t5's problem p2's,
	// and t6's file isn't the one its hash names.
	for i, id := range []string{"t3", "t4", "t5", "t6"} {
		w.write(olivia, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Bad spec " + id, "contentHash": sha(id),
			"status": "open", "createdAt": w.stamp(10 + i)}))
	}
	w.spec("t3", "s3", "apiVersion: [not a spec\n")
	w.spec("t4", "s4", specBody("t9", ""))
	w.spec("t5", "s5", strings.Replace(specBody("t5", ""), "problem: p1", "problem: p2", 1))
	w.specAs("t6", "s6", sha("another file"), specBody("t6", ""), lockedTest)
	for _, id := range []string{"s3", "s4", "s5"} {
		w.attack(reviewer, id, map[string]string{"plus-one": wrongDouble})
	}
	// The desk records no attack on a spec whose file isn't its hash's,
	// so this one is written as if it had.
	atk := problems.Attack{Fakes: []problems.AttackFake{{Name: "plus-one", Kind: problems.FakeOther, Patch: w.patch(wrongDouble)}}}
	body, hash, err := atk.Encode()
	if err != nil {
		t.Fatal(err)
	}
	w.write(deskToken, create("attacks/s6-reviewer", map[string]any{"problem": "p1", "task": "t6", "spec": "s6",
		"specHash": sha("another file"), "assistant": "reviewer", "model": reviewer.AgentRev, "fakes": 1, "flags": 0,
		"body": body, "hash": hash, "createdAt": w.stamp(20)}))
	before := s.count()
	w.cards(0)
	if s.count() != before {
		t.Fatalf("%d spec checks of specs that can't be checked", s.count()-before)
	}
	for _, id := range []string{"s3", "s4", "s5", "s6"} {
		if n := len(w.cardsOn(id)); n != 0 {
			t.Fatalf("%d cards for %s, which can't be checked", n, id)
		}
		if _, ok := w.worker.later["specs/"+id]; !ok {
			t.Fatalf("%s isn't waiting: %v", id, w.worker.later)
		}
	}
}

// A branch the checker can't fetch writes no card, and the spec waits.
func TestCardWriterNeedsTheBranch(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	w.worker.Repo.Branch = "gone"
	w.cards(0)
	if n := len(w.cardsOn("s2")); n != 0 || s.count() != 0 {
		t.Fatalf("%d cards on s2 after %d spec checks", n, s.count())
	}
	if _, ok := w.worker.later["specs/s2"]; !ok {
		t.Fatalf("s2 isn't waiting: %v", w.worker.later)
	}
	w.worker.Repo.Branch = ""
	w.advance(time.Minute)
	w.cards(1)
}

// A problem the checker can't read is an error.
func TestCardWriterCantRead(t *testing.T) {
	w, _ := cardsWorld(t)
	w.worker.Data = as(w.url+"/nope", checkerToken)
	if n, err := w.worker.Cards(context.Background()); err == nil || n != 0 {
		t.Fatalf("Cards wrote %d, %v: want an error", n, err)
	}
}

// Run checks hand-ins, writes cards and marks tasks whose work has merged
// until it is stopped. Every so often it looks for reverted work, and for
// pull requests that no longer merge.
func TestWorkerRun(t *testing.T) {
	w, s := cardsWorld(t)
	pullRequest(t, w.remote, 1, rightDouble)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.worker.Run(ctx, 10*time.Millisecond)
		close(done)
	}()
	judged := func(handin string) func() bool {
		return func() bool {
			_, err := w.reader.Get(context.Background(), "verdicts/"+handin)
			return err == nil
		}
	}
	deadline := time.Now().Add(time.Minute)
	wait := func(what string, is func() bool) {
		t.Helper()
		for !is() {
			if time.Now().After(deadline) {
				t.Fatalf("no %s after a minute", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// round waits until it has looked for merged and reverted work once
	// more since spec's card was written. It lists the hand-ins first, so it
	// finds one that comes after another's verdict only once it has.
	round := func(spec string, handins ...string) {
		t.Helper()
		wait("card on "+spec, func() bool { return len(w.cardsOn(spec)) == 1 })
		for _, h := range handins {
			w.handin(bob, h, "t2", "a spec nobody wrote", pr(1), 20)
			wait("verdict on "+h, judged(h))
		}
	}
	wait("verdict on h1", judged("h1"))
	round("s2", "n1", "n2")
	squash(t, w.remote, 1)
	w.statusIs("t1", "done")
	git(t, w.remote, "revert", "--no-edit", "HEAD")
	w.spec("t2", "s3", specBody("t2", "")+"# again\n")
	w.attack(reviewer, "s3", map[string]string{"plus-one": wrongDouble})
	round("s3", "n3", "n4")
	if s := w.get("tasks/t1")["status"]; s != "done" {
		t.Fatalf("t1 is %v right after the revert: it looks for one every time round", s)
	}
	w.advance(looksEvery)
	w.statusIs("t1", "open")
	pullRequest(t, w.remote, 3, thirdRight)
	w.handin(alice, "h3", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(3), 21)
	wait("verdict on h3", judged("h3"))
	onMain(t, w.remote, "calc/double.go", otherRight)
	wait("second look at h3", func() bool {
		w.advance(looksEvery)
		_, err := w.reader.Get(context.Background(), "rejections/h3-conflict")
		return err == nil
	})
	cancel()
	<-done
}

// While the checker is on a card, a hand-in comes in and another's work
// merges. Both go before the next card.
func TestHandinsGoBetweenCards(t *testing.T) {
	w, s := cardsWorld(t)
	for n, id := range []string{"t3", "t4"} {
		w.write(olivia, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Double, as " + id, "contentHash": sha(id),
			"status": "open", "createdAt": w.stamp(6 + n)}))
	}
	w.spec("t3", "s3", specBody("t3", ""))
	w.spec("t4", "s4", specBody("t4", ""))
	w.lock("t4", "s4", specBody("t4", ""))
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.attack(reviewer, "s3", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 1, rightDouble)
	pullRequest(t, w.remote, 2, rightDouble)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)

	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	saw := map[string][]string{}
	s.check = func(j SpecJob) (*problems.Card, error) {
		id := j.Spec.Metadata.Name
		if id == "t2" {
			w.handin(alice, "h2", "t4", specBody("t4", ""), pr(2), 20)
			squash(t, w.remote, 1)
		}
		for _, p := range []string{"verdicts/h1", "verdicts/h2"} {
			if _, err := w.reader.Get(context.Background(), p); err == nil {
				saw[id] = append(saw[id], p)
			}
		}
		saw[id] = append(saw[id], "t1 "+str(w.get("tasks/t1"), "status"))
		if id == "t3" {
			stop()
		}
		return madeUp(j), nil
	}
	w.worker.Grace = time.Minute
	w.worker.Run(ctx, time.Hour)
	want := map[string][]string{"t2": {"verdicts/h1", "t1 open"}, "t3": {"verdicts/h1", "verdicts/h2", "t1 done"}}
	if !maps.EqualFunc(saw, want, slices.Equal) {
		t.Fatalf("when it checked each spec, there were %v, want %v", saw, want)
	}
}

// A card with many wrong fixes takes a while, and a hand-in that comes in meanwhile waits
// for no more than the run that the checker is on. If several could see to it, one does.
func TestHandinsGoBetweenRuns(t *testing.T) {
	w, s := cardsWorld(t)
	w.tracked()
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	pullRequest(t, w.remote, 1, rightDouble)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	verdict := func() bool {
		_, err := w.reader.Get(ctx, "verdicts/h1")
		return err == nil
	}
	w.worker.Grace = time.Minute
	s.check = func(j SpecJob) (*problems.Card, error) {
		defer stop()
		j.Step(2, 3)
		if j.Between() {
			t.Error("there was a hand-in before anybody handed in")
		}
		if got := w.on(); got != "t2 card 2/3 0 0" {
			t.Errorf("with nothing between, the live feed has the checker on %q", got)
		}
		w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
		w.runner.before = func(Job) error { return errors.New("no sandbox became ready") }
		if !j.Between() || verdict() {
			t.Error("it should say that it was on a hand-in, though nothing came of that")
		}
		w.advance(time.Minute)
		w.runner.before = func(Job) error {
			if j.Between() {
				t.Error("two were at the hand-ins at the same time")
			}
			return nil
		}
		if !j.Between() || !verdict() {
			t.Errorf("the hand-in has a verdict: %v", verdict())
		}
		if j.Between() {
			t.Error("it checked the hand-in twice")
		}
		return madeUp(j), nil
	}
	w.worker.Run(ctx, time.Hour)
	if n, cards := w.runner.count(), len(w.cardsOn("s2")); n != 2 || cards != 1 {
		t.Errorf("%d checks of the hand-in and %d cards, want one that couldn't run, one that did, and a card", n, cards)
	}
}

// A rollout tells the checker to stop while it is on a card. It finishes that, and the next
// checker waits. So it goes on with the hand-ins for as long, and takes nothing after that.
func TestHandinsGoWhileTheLastCardIsMade(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	for n := 1; n <= 2; n++ {
		pullRequest(t, w.remote, n, rightDouble)
	}
	verdict := func(id string) bool {
		_, err := w.reader.Get(context.Background(), "verdicts/"+id)
		return err == nil
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	w.worker.Grace = time.Minute
	s.check = func(j SpecJob) (*problems.Card, error) {
		stop()
		w.handin(alice, "h1", "t1", body, pr(1), 10)
		if !j.Between() || !verdict("h1") {
			t.Errorf("told to stop while it was on a card, it left a hand-in to the next checker: %v", verdict("h1"))
		}
		w.handin(alice, "h2", "t1", body, pr(2), 11)
		return madeUp(j), nil
	}
	w.worker.Run(ctx, time.Hour)
	if cards := len(w.cardsOn("s2")); cards != 1 || verdict("h2") {
		t.Errorf("%d cards, and it took a hand-in after that: %v", cards, verdict("h2"))
	}
}

// Work that merged is on the board before the next hand-in's check, not after all that wait.
func TestMergesGoBetweenHandins(t *testing.T) {
	w, _ := cardsWorld(t)
	for n, id := range []string{"t3", "t4", "t5"} {
		w.write(olivia, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Double, as " + id, "contentHash": sha(id),
			"status": "open", "createdAt": w.stamp(6 + n)}))
		w.spec(id, "s-"+id, specBody(id, ""))
		w.lock(id, "s-"+id, specBody(id, ""))
	}
	pullRequest(t, w.remote, 1, rightDouble)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)
	squash(t, w.remote, 1)
	pullRequest(t, w.remote, 2, otherRight)
	w.handin(alice, "h2", "t3", specBody("t3", ""), pr(2), 11)
	w.once(1)
	for n, id := range []string{"t4", "t5"} {
		pullRequest(t, w.remote, 3+n, thirdRight)
		w.handin(alice, fmt.Sprintf("h%d", 3+n), id, specBody(id, ""), pr(3+n), 20+n)
	}

	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	var saw []string
	w.runner.before = func(Job) error {
		saw = append(saw, str(w.get("tasks/t1"), "status")+" "+str(w.get("tasks/t3"), "status"))
		if len(saw) == 1 {
			squash(t, w.remote, 2)
		} else {
			stop()
		}
		return nil
	}
	w.worker.Grace = time.Minute
	w.worker.Run(ctx, time.Hour)
	if want := []string{"done open", "done done"}; !slices.Equal(saw, want) {
		t.Fatalf("before the two checks, the tasks whose work merged were %q, want %q", saw, want)
	}
}

// A checker that is told to stop finishes the check it is on, records what
// came of it, in the live feed too, and takes no other. Without the time
// to, it leaves the check to the next one.
func TestWorkerStops(t *testing.T) {
	for _, c := range []struct {
		name  string
		grace time.Duration
		done  int
		// live is where the live feed has t1 after its hand-in's check, and
		// t2 after its spec's.
		live []string
	}{{"finishes", time.Minute, 1, []string{" verified checker merge-waiting", " waiting-for-lock agent:house lock-waiting"}}, {"is cut off", 0, 0, []string{"", ""}}} {
		t.Run(c.name, func(t *testing.T) {
			w, s := cardsWorld(t)
			w.worker.Grace = c.grace
			w.write(olivia, create("tasks/t3", map[string]any{"problem": "p1", "title": "Double, a third time", "contentHash": sha("t3"),
				"status": "open", "createdAt": w.stamp(6)}))
			w.spec("t3", "s3", specBody("t3", ""))
			for n := 1; n <= 2; n++ {
				pullRequest(t, w.remote, n, rightDouble)
				w.handin(alice, fmt.Sprintf("h%d", n), "t1", specBody("t1", sha(holdoutBody("t1"))), pr(n), 10*n)
				w.attack(reviewer, fmt.Sprintf("s%d", n+1), map[string]string{"plus-one": wrongDouble})
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			w.runner.before = func(Job) error { stop(); return nil }
			if n, err := w.worker.Once(ctx); n != c.done || !errors.Is(err, context.Canceled) || w.runner.count() != 1 {
				t.Errorf("hand-ins: %d verdicts, %v, after %d checks", n, err, w.runner.count())
			}
			if got := w.live("t1"); got != c.live[0] {
				t.Errorf("t1 is %q in the live feed, want %q", got, c.live[0])
			}
			ctx, stop = context.WithCancel(context.Background())
			defer stop()
			s.check = func(j SpecJob) (*problems.Card, error) { stop(); return madeUp(j), nil }
			if n, err := w.worker.Cards(ctx); n != c.done || !errors.Is(err, context.Canceled) || s.count() != 1 {
				t.Errorf("specs: %d cards, %v, after %d checks", n, err, s.count())
			}
			if got := w.live("t2"); got != c.live[1] {
				t.Errorf("t2 is %q in the live feed, want %q", got, c.live[1])
			}
		})
	}
}

// A card another checker wrote first stands, and this one forgets the
// spec.
func TestCardWriterLosesTheRace(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	s.check = func(SpecJob) (*problems.Card, error) { return nil, errors.New("no sandbox became ready") }
	w.cards(0)
	w.advance(time.Minute)
	s.check = func(j SpecJob) (*problems.Card, error) {
		c := madeUp(j)
		p, data, err := desk.CardDoc(*c, "s2", w.now())
		if err != nil {
			return nil, err
		}
		w.write(checkerToken, create(p, data))
		return c, nil
	}
	w.cards(0)
	if n := len(w.cardsOn("s2")); n != 1 {
		t.Fatalf("%d cards on s2", n)
	}
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// The checker stops the check of a spec that no longer waits for its card,
// and takes what waits then: with another attack, the same spec again.
func TestCardWriterGivesUp(t *testing.T) {
	newer := strings.Replace(specBody("t2", ""), "is 2n", "is twice n", 1)
	for _, c := range []struct {
		name string
		by   func(w *world)
		want []string // each check's spec and attacks
	}{
		{"a newer version", func(w *world) { w.spec("t2", "s2b", newer) }, []string{"t2 1", "t3 1"}},
		{"another attack", func(w *world) { w.attack(critic, "s2", map[string]string{"plus-one": wrongDouble}) }, []string{"t2 1", "t2 2", "t3 1"}},
		{"its task is closed", func(w *world) {
			w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "tasks/t2", UpdateMask: []string{"status"}, Data: map[string]any{"status": "closed"}})
		}, []string{"t2 1", "t3 1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, s := cardsWorld(t)
			var log bytes.Buffer
			w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
			w.worker.Watch = 5 * time.Millisecond
			w.write(olivia, create("tasks/t3", map[string]any{"problem": "p1", "title": "Double, a third time", "contentHash": sha("t3"),
				"status": "open", "createdAt": w.stamp(6)}))
			w.spec("t3", "s3", specBody("t3", ""))
			w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
			w.attack(reviewer, "s3", map[string]string{"plus-one": wrongDouble})
			s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
			var checked []string
			s.during = func(ctx context.Context, j SpecJob) {
				if checked = append(checked, fmt.Sprintf("%s %d", j.Spec.Metadata.Name, len(j.Attacks))); len(checked) > 1 {
					return
				}
				c.by(w)
				select {
				case <-ctx.Done():
				case <-time.After(30 * time.Second):
					t.Error("the check went on for 30 seconds")
				}
			}
			w.cards(len(c.want) - 1)
			if !slices.Equal(checked, c.want) {
				t.Errorf("checked %q, want %q", checked, c.want)
			}
			if n := len(w.cardsOn("s2")); n != len(c.want)-2 {
				t.Errorf("%d cards on s2", n)
			}
			if len(w.worker.later) != 0 {
				t.Errorf("still waiting on %v", w.worker.later)
			}
			if got := log.String(); !strings.Contains(got, `level=INFO msg="card given up" spec=specs/s2 attacks=1 err="nobody waits`) ||
				strings.Contains(got, "level=WARN") {
				t.Errorf("the log:\n%s", got)
			}
		})
	}
}

// looks counts the requests made once it is on, and answers 503 to the
// first ones, up to deaf.
type looks struct {
	mu      sync.Mutex
	on      bool
	n, deaf int
	enough  chan struct{} // closed once the desk has read who waits three times
}

func (l *looks) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.on {
		return res, nil
	}
	switch l.n++; {
	case l.n <= l.deaf:
		_ = res.Body.Close()
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Request: r, Body: http.NoBody}, nil
	case l.n == l.deaf+3*5: // it reads five collections each time
		close(l.enough)
	}
	return res, nil
}

// A check goes on while its spec waits for the card, and while nobody can
// say whether it does.
func TestCardWriterGoesOn(t *testing.T) {
	w, s := cardsWorld(t)
	w.worker.Watch = time.Millisecond
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	l := &looks{deaf: 3, enough: make(chan struct{})}
	w.worker.Data.HTTP = &http.Client{Transport: l}
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	s.during = func(ctx context.Context, _ SpecJob) {
		l.mu.Lock()
		l.on = true
		l.mu.Unlock()
		select {
		case <-l.enough:
		case <-ctx.Done():
			t.Error("the check was stopped")
		case <-time.After(30 * time.Second):
			t.Error("30 seconds with too few looks")
		}
	}
	w.cards(1)
	if n := len(w.cardsOn("s2")); n != 1 || s.count() != 1 {
		t.Fatalf("%d cards on s2 after %d checks", n, s.count())
	}
}

// The checker looks at what waits before each check, not only once: while
// it was on s2, s3 was replaced and s4 attacked.
func TestCardWriterLooksAgain(t *testing.T) {
	w, s := cardsWorld(t)
	for i, id := range []string{"3", "4"} {
		w.write(olivia, create("tasks/t"+id, map[string]any{"problem": "p1", "title": "Double, time " + id, "contentHash": sha("t" + id),
			"status": "open", "createdAt": w.stamp(6 + i)}))
		w.spec("t"+id, "s"+id, specBody("t"+id, ""))
	}
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.attack(reviewer, "s3", map[string]string{"plus-one": wrongDouble})
	s.check = func(j SpecJob) (*problems.Card, error) { return madeUp(j), nil }
	s.during = func(_ context.Context, j SpecJob) {
		if j.Spec.Metadata.Name == "t2" {
			w.spec("t3", "s3b", strings.Replace(specBody("t3", ""), "is 2n", "is twice n", 1))
			w.attack(reviewer, "s4", map[string]string{"plus-one": wrongDouble})
		}
	}
	w.cards(2)
	for spec, want := range map[string]int{"s2": 1, "s3": 0, "s3b": 0, "s4": 1} {
		if n := len(w.cardsOn(spec)); n != want {
			t.Errorf("%d cards on %s, want %d", n, spec, want)
		}
	}
	if s.count() != 2 {
		t.Errorf("%d checks, want 2", s.count())
	}
}

// A spec that still waits after its check, here because the card in its
// place can't be read, isn't checked again in the same pass.
func TestCardWriterChecksOnceAPass(t *testing.T) {
	w, s := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	s.check = func(j SpecJob) (*problems.Card, error) {
		c := madeUp(j)
		if s.count() == 1 {
			p, data, err := desk.CardDoc(*c, "s2", w.now())
			if err != nil {
				return nil, err
			}
			data["body"] = "{"
			w.write(checkerToken, create(p, data))
		}
		return c, nil
	}
	for want := 1; want < 3; want++ {
		w.cards(0)
		if n := s.count(); n != want {
			t.Fatalf("%d checks after %d passes", n, want)
		}
	}
}

// With no spec runner, the worker writes no card.
func TestCardWriterNeedsASpecRunner(t *testing.T) {
	w, _ := cardsWorld(t)
	w.attack(reviewer, "s2", map[string]string{"plus-one": wrongDouble})
	w.worker.Specs = nil
	w.cards(0)
	if n := len(w.cardsOn("s2")); n != 0 {
		t.Fatalf("%d cards on s2", n)
	}
}

func TestRepoHead(t *testing.T) {
	remote := newRemote(t, nil)
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	head, err := r.Head(context.Background())
	if err != nil || head != git(t, remote, "rev-parse", "main") {
		t.Fatalf("head %s, %v", head, err)
	}
	git(t, remote, "checkout", "-q", "-b", "next")
	writeFile(t, remote, "next.txt", "next\n")
	git(t, remote, "add", "-A")
	git(t, remote, "commit", "-q", "-m", "next")
	git(t, remote, "checkout", "-q", "main")
	r.Branch = "next"
	if head, err = r.Head(context.Background()); err != nil || head != git(t, remote, "rev-parse", "next") {
		t.Fatalf("head of next %s, %v", head, err)
	}
	r.Branch = "gone"
	if _, err := r.Head(context.Background()); err == nil {
		t.Fatal("the head of a branch the remote doesn't have")
	}
}

// Once a fetch returns, git does nothing more in the mirror: its
// housekeeping, which newer versions of git run in the background, is
// done, so nothing writes to the mirror behind a check.
func TestRepoLeavesNoGitRunning(t *testing.T) {
	if _, err := os.Stat("/proc/self/cwd"); err != nil {
		t.Skip("needs /proc")
	}
	remote := newRemote(t, nil)
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	for i := range 10 {
		writeFile(t, remote, "n.txt", strconv.Itoa(i)+"\n")
		git(t, remote, "add", "-A")
		git(t, remote, "commit", "-q", "-m", "n")
		if _, err := r.Head(context.Background()); err != nil {
			t.Fatal(err)
		}
		if cmds := runningIn(t, r.Dir); len(cmds) > 0 {
			t.Fatalf("still running in the mirror after fetch %d: %q", i, cmds)
		}
	}
}

// runningIn lists the command lines of the processes working in dir.
func runningIn(t *testing.T, dir string) []string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	cwds, err := filepath.Glob("/proc/[0-9]*/cwd")
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, link := range cwds {
		// A process that has ended, or another user's, has no cwd to read.
		if cwd, err := os.Readlink(link); err != nil || cwd != dir {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(link), "cmdline"))
		cmds = append(cmds, strings.TrimRight(strings.ReplaceAll(string(b), "\x00", " "), " "))
	}
	return cmds
}
