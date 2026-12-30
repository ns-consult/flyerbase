package desk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// adding is a spec file with a test of its own file added, and every locked test
// that it names.
func adding(body, test string) (string, map[string]string) {
	source, files := strings.ToLower(test)+"_test.go", testFiles()
	files["tests/"+source] = strings.ReplaceAll(lockedTest, "TestDouble", test)
	body = strings.Replace(body, "    mustPass:\n", "    - path: calc/"+source+"\n      source: tests/"+source+"\n      sha256: "+sum(files["tests/"+source])+"\n    mustPass:\n", 1)
	return strings.Replace(body, "tests: [TestDouble", "tests: [TestDouble, "+test, 1), files
}

// objecting is an objection to the change of a task whose tests are version id,
// with one more test that shows it.
func objecting(task, id, test string) Found {
	f := Found{Says: "It is wrong for 7.", Objects: true}
	f.Spec, f.Files = adding(specBody("auto", task)+"# "+id+"\n", test)
	return f
}

// waits are the specs of problem auto that the checker has a card to write for.
func (w *world) waits() []CardWait {
	w.t.Helper()
	out, err := (&Desk{Data: as(w.url, checkerClaims)}).WaitingForCards(context.Background(), "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// triedOn has the checker try the tests that an agent brought on the change that
// they are against, which fails them unless how says otherwise.
func (w *world) triedOn(task, spec string, how func(*problems.Card)) string {
	w.t.Helper()
	i := slices.IndexFunc(w.waits(), func(cw CardWait) bool { return lastSegment(cw.Spec.Path) == spec })
	if i < 0 {
		w.t.Fatalf("%s doesn't wait for a card", spec)
	}
	cw := w.waits()[i]
	c := testCard("auto", task, str(cw.Spec.Data, "body"), true, problems.RiskLow)
	c.Base = cw.Against.Base
	c.Against = &problems.AgainstCheck{Handin: cw.Against.Handin, Patch: sum(cw.Against.Head), Fails: true, Gate: problems.GateMustPass,
		Tests: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestSeven"}}}, Detail: "./calc TestSeven: Double(7) = 15, want 14"}
	for _, f := range cw.Earlier {
		c.Fakes = append(c.Fakes, problems.FakeCheck{Name: f.Name, Attack: f.Attack, Patch: sum(string(f.Patch)), Caught: true, Gate: problems.GateMustPass})
	}
	if how != nil {
		how(&c)
	}
	w.advance(time.Minute)
	path, data := w.card(c, spec, w.now())
	checkSchema(w.t, "cards", data)
	return lastSegment(path)
}

// blocked puts a finding on a card that keeps its spec from being locked.
func blocked(c *problems.Card, kind, detail string) {
	c.Lockable = false
	c.Findings = append(c.Findings, problems.Finding{Kind: kind, Blocks: true, Detail: detail})
}

// An agent that objects to a change can bring tests that show why. They are a
// version that only adds to the one that the change passed. The checker tries them
// on the change by itself, and what came of it stands beside the objection. Until
// somebody locks them, nothing else changes for the task.
func TestObjectionBringsTests(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	gemini, claude := oliviasGemini.assistant(), oliviasClaude
	// Its tests are locked although two wrong fixes get past them. They catch one that
	// got past the version before, so they still do with more tests beside them.
	w.draft("a1", "one")
	w.tries(codex, "one", "stub", "constant", "special")
	w.checked("a1", "one", map[string]string{"stub": "passes", "constant": "passes"})
	w.draft("a1", "two")
	w.tries(codex, "two", "x", "y", "z")
	w.checked("a1", "two", map[string]string{"stub": "passes", "y": "passes"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	id := w.finished(claude.claims(), claude.caller(), "a1", seventh)
	before := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1")
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	was, _ := w.live("auto")

	f := objecting("a1", "two", "TestSeven")
	f.Tokens = 900
	r := w.founds(gemini, id, f)
	spec := id + "-" + sum(f.Spec)[:16]
	want := Reading{Handin: id, Task: "a1", Holder: "olivia", Agent: gemini.Agent, Model: gemini.Model, Seat: SeatOwn, Objects: true, Says: f.Says,
		Test: &Brought{Spec: spec}, Tokens: 900, At: w.now()}
	if !sameJSON(r, want) {
		t.Fatalf("the reading is %s, want %s", mustJSON(t, r), mustJSON(t, want))
	}
	kept := w.get("specs/" + spec)
	checkSchema(t, "specs", kept)
	if !reflect.DeepEqual(kept, map[string]any{"problem": "auto", "task": "a1", "hash": sum(f.Spec), "body": f.Spec, "against": id, "adds": "two",
		"files": map[string]any{"tests/double_test.go": lockedTest, "tests/testseven_test.go": f.Files["tests/testseven_test.go"]},
		"agent": gemini.Agent, "model": gemini.Model, "writer": "olivia", "createdAt": stamp(w.now())}) {
		t.Fatalf("it is kept as %v", kept)
	}
	if a, c := w.readings("a1", id); !sameJSON(a, []Reading{want}) || !sameJSON(c, a) {
		t.Fatalf("everyone sees %s beside its attempt and %s beside the change", mustJSON(t, a), mustJSON(t, c))
	}

	// It isn't a version for anyone to attack or lock, and the locked one is still
	// the task's newest. Only whoever is asked to merge the change reads something else.
	ts := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1")
	before.Attention[0].Detail += " An agent that read it objects: " + f.Says
	before.Attention[0].Fix = "Find out first whether that agent is right. If it isn't, c" + strings.TrimPrefix(before.Attention[0].Fix, "C")
	before.TriesNext = "" // it was read, so nobody tries how it could break any more
	if ts.Attempts[0].Readings, ts.Tokens = nil, before.Tokens; !sameJSON(ts, before) {
		t.Fatalf("a1 is %s, and was %s", mustJSON(t, ts), mustJSON(t, before))
	}
	if q, err := w.desk.Locks(ctx, as(w.url, asOlivia), "olivia", "auto"); err != nil || len(q.Cards) != 0 {
		t.Fatalf("the lock queue has %+v, %v", q.Cards, err)
	}
	if v, err := w.reviewOf(codex); !errors.Is(err, ErrNoReview) {
		t.Fatalf("codex is to attack %+v, %v", v, err)
	}
	if p, err := w.newVersion(claude, "a1", "two", 0); err != nil || p.New || p.Spec != "two" {
		t.Fatalf("the locked version published again: %+v, %v", p, err)
	}

	// The checker is to try it on the change, and on what got past the tests before.
	ws := w.waits()
	if len(ws) != 1 || ws[0].Spec.Path != "specs/"+spec || !reflect.DeepEqual(ws[0].Against, &Against{Handin: id, Base: passedBase, Head: passedHead}) || len(ws[0].Attacks) != 0 {
		t.Fatalf("the checker's work is %+v", ws)
	}
	var earlier []string
	for _, e := range ws[0].Earlier {
		earlier = append(earlier, e.Name)
	}
	if !slices.Equal(earlier, []string{"stub", "y"}) {
		t.Fatalf("and it tries %q as well", earlier)
	}
	// While it does, nobody else's tests are needed.
	second := objecting("a1", "two", "TestEight")
	if _, err := w.desk.Read(ctx, codex, "auto", id, second); err == nil || err.Error() != gemini.Agent+" has brought tests against "+id+", which wait for the checker: say what you found without yours" {
		t.Fatalf("codex brings some too: %v", err)
	}
	w.founds(codex, id, Found{Says: "It looks right to me."})
	news := was.Tasks["a1"]
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	if now, _ := w.live("auto"); now.Tasks["a1"].Readings != 2 || now.Tasks["a1"].Tried != 0 {
		t.Fatalf("before the checker has tried it, the live feed says of a1 %+v", now.Tasks["a1"])
	}

	card := w.triedOn("a1", spec, func(c *problems.Card) { // one that got past before still does
		c.Fakes[0].Caught, c.Fakes[0].Gate = false, ""
		blocked(c, problems.FindFakePasses, "Fake stub passes every gate.")
	})
	want.Test = &Brought{Spec: spec, Card: card, Result: TestsShow, Tests: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestSeven"}}},
		Detail: "./calc TestSeven: Double(7) = 15, want 14"}
	a, c := w.readings("a1", id)
	if len(a) != 2 || !sameJSON(a[0], want) || !sameJSON(c, a) {
		t.Fatalf("once it is tried, %s stand beside the change, want %s first", mustJSON(t, a), mustJSON(t, want))
	}
	if ws := w.waits(); len(ws) != 0 {
		t.Fatalf("there is still %+v to try", ws)
	}
	if n := w.byRules(); n != 0 {
		t.Fatalf("the rules locked %d specs", n)
	}
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", card); err != nil || v.State != CardAgainst || v.Against != id || v.Rules != "" ||
		!reflect.DeepEqual(v.Earlier, []EarlierFake{{Name: "stub", Spec: "two", Now: EarlierPasses}, {Name: "y", Spec: "two", Now: EarlierCaught}, {Name: "constant", Spec: "one", Now: EarlierCaught}}) {
		t.Fatalf("its card is %s of %q, %q, and says of fakes before it %+v, %v", v.State, v.Against, v.Rules, v.Earlier, err)
	}
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	now, _ := w.live("auto")
	if news.Readings, news.Tried = 2, 1; !reflect.DeepEqual(now.Tasks["a1"], news) || was.Tasks["a1"].Tried != 0 {
		t.Fatalf("the live feed says of a1 %+v, and before it was read %+v", now.Tasks["a1"], was.Tasks["a1"])
	}
	if _, err := w.desk.Read(ctx, Assistant{Agent: "house", Model: "gpt-5"}, "auto", id, second); err == nil || err.Error() != "the tests that "+gemini.Agent+" brought show already that something is wrong with "+id+": say what you found without yours" {
		t.Fatalf("a third brings some: %v", err)
	}

	// The same again is a call whose answer was lost, also when other tests came
	// along or none. Then it is another objection.
	w.advance(time.Minute)
	if again := w.founds(gemini, id, f); !again.At.Equal(want.At) || again.Test.Spec != spec {
		t.Fatalf("said again, it is %s", mustJSON(t, again))
	}
	for _, other := range []Found{{Says: f.Says, Objects: true}, objecting("a1", "two", "TestEight")} {
		if _, err := w.desk.Read(ctx, gemini, "auto", id, other); !errors.Is(err, ErrRead) {
			t.Fatalf("with other tests: %v", err)
		}
	}
	if docs := w.docs("specs", "auto"); len(docs) != 3 {
		t.Fatalf("the desk keeps %d versions", len(docs))
	}

	// What got past a version that nobody locked isn't said of it later on.
	w.draft("a1", "three")
	w.tries(codex, "three", "p", "q", "r")
	third := w.checked("a1", "three", map[string]string{"y": "passes"})
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", third); err != nil ||
		!reflect.DeepEqual(v.Earlier, []EarlierFake{{Name: "stub", Spec: "two", Now: EarlierCaught}, {Name: "y", Spec: "two", Now: EarlierPasses}, {Name: "constant", Spec: "one", Now: EarlierCaught}}) {
		t.Fatalf("the next version's card says of fakes before it %+v, %v", v.Earlier, err)
	}
}

// The card on tests that only add to others runs the wrong fixes that nothing shows
// those to catch. The rest is caught with more tests beside them too, also once the next
// ones add to these.
func TestAddedTestsRunWhatIsOpen(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	opus, gemini := alicesOpus, oliviasGemini.assistant()
	w.draft("a1", "one")
	w.tries(codex, "one", "stub", "constant", "special")
	w.checked("a1", "one", map[string]string{"stub": "passes", "constant": "passes", "special": "passes"})
	w.draft("a1", "two")
	w.tries(codex, "two", "x", "y", "z")
	w.checked("a1", "two", map[string]string{"stub": "passes", "constant": "passes", "special": "passes", "y": "passes"})
	w.tries(gemini, "two", "v") // so it gets another card, and that one counts
	w.checked("a1", "two", map[string]string{"stub": "passes", "special": "untested", "y": "passes"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}

	// brings has gemini object to opus' next change, and the checker try that, whose
	// card it returns.
	brings := func(pull string, f Found, want []string, how func(c *problems.Card)) CardView {
		t.Helper()
		spec := w.founds(gemini, w.finished(opus.claims(), opus.caller(), "a1", pull), f).Test.Spec
		var got []string
		for _, e := range w.waits()[0].Earlier {
			got = append(got, e.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the card on %s runs %q, want %q", spec, got, want)
		}
		v, err := w.desk.Card(context.Background(), as(w.url, asOlivia), "olivia", w.triedOn("a1", spec, how))
		if err != nil || v.State != CardAgainst {
			t.Fatalf("its card is %s, %v", v.State, err)
		}
		return v
	}
	f := objecting("a1", "two", "TestSeven")
	v := brings(seventh, f, []string{"stub", "y", "special"}, func(c *problems.Card) {
		c.Fakes[1].Caught, c.Fakes[1].Untested, c.Fakes[1].Gate = false, true, problems.GateApply
	})
	if want := []EarlierFake{{"stub", "two", EarlierCaught}, {"y", "two", EarlierUntested}, {"constant", "one", EarlierCaught}, {"special", "one", EarlierCaught}}; !slices.Equal(v.Earlier, want) {
		t.Fatalf("it says of the ones before %+v, want %+v", v.Earlier, want)
	}
	if _, err := w.yes(as(w.url, asOlivia), v.Card); err != nil {
		t.Fatal(err)
	}
	w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen))

	next := Found{Says: "It is wrong for 8.", Objects: true}
	next.Spec, next.Files = adding(f.Spec, "TestEight")
	maps.Copy(next.Files, f.Files)
	v = brings("https://github.com/o/r/pull/8", next, []string{"y"}, nil)
	if want := []EarlierFake{{"stub", "two", EarlierCaught}, {"y", "two", EarlierCaught}, {"constant", "one", EarlierCaught}, {"special", "one", EarlierCaught}}; !slices.Equal(v.Earlier, want) {
		t.Fatalf("the next one says of the ones before %+v, want %+v", v.Earlier, want)
	}
}

// Tests that don't show anything stop nobody else from bringing better ones. An
// objection that tests show comes before every other.
func TestTestsThatShowNothing(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0")
	w.locked("a1", "one")
	w.locked("a2", "two")
	opus, gemini, house := alicesOpus, oliviasGemini.assistant(), Assistant{Agent: "house", Model: "gpt-5"}
	first := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	second := w.finished(opus.claims(), opus.caller(), "a2", "https://github.com/o/r/pull/8")

	// The change passes them.
	r := w.founds(gemini, first, objecting("a1", "one", "TestSeven"))
	passes := "The change that this version was written against passes its tests."
	w.triedOn("a1", r.Test.Spec, func(c *problems.Card) {
		c.Against.Fails, c.Against.Gate, c.Against.Tests = false, "", nil
		c.Findings = append(c.Findings, problems.Finding{Kind: problems.FindNoFakes, Detail: "No fakes were tried."})
		blocked(c, problems.FindShowsNothing, passes)
	})
	if a, _ := w.readings("a1", first); len(a) != 1 || a[0].Test.Result != TestsShowNothing || a[0].Test.Detail != passes || a[0].Test.Tests != nil || a[0].Test.Card == "" {
		t.Fatalf("beside the change stand %s", mustJSON(t, a))
	}
	w.advance(time.Minute)
	r = w.founds(codex, first, objecting("a1", "one", "TestEight"))
	// A card that says nothing of the change is as good as none.
	w.triedOn("a1", r.Test.Spec, func(c *problems.Card) { c.Against = nil })
	if a, _ := w.readings("a1", first); len(a) != 2 || a[0].Test.Result != TestsShowNothing || !reflect.DeepEqual(a[1].Test, &Brought{Spec: r.Test.Spec}) {
		t.Fatalf("beside the change stand %s", mustJSON(t, a))
	}
	w.triedOn("a1", r.Test.Spec, nil)
	a, _ := w.readings("a1", first)
	if len(a) != 2 || a[0].Agent != codex.Agent || a[0].Test.Result != TestsShow || a[1].Test.Result != TestsShowNothing {
		t.Fatalf("beside the change stand %s", mustJSON(t, a))
	}

	// The change fails them, and so would any other: something is wrong with them.
	r = w.founds(gemini, second, objecting("a2", "two", "TestSeven"))
	w.triedOn("a2", r.Test.Spec, func(c *problems.Card) {
		blocked(c, problems.FindFakePasses, "Fake stub passes every gate.")
		blocked(c, problems.FindTakesPlace, "calc/testseven_test.go would take the place of a file that the repository has.")
	})
	a, _ = w.readings("a2", second)
	if len(a) != 1 || a[0].Test.Result != TestsShowNothing || a[0].Test.Detail != "calc/testseven_test.go would take the place of a file that the repository has." || a[0].Test.Tests != nil {
		t.Fatalf("beside the second change stand %s", mustJSON(t, a))
	}
	// Nor does a card count for more than it says of the change, whatever else it says.
	r = w.founds(house, second, objecting("a2", "two", "TestNine"))
	w.triedOn("a2", r.Test.Spec, func(c *problems.Card) { c.Against.Fails = false })
	a, _ = w.readings("a2", second)
	if len(a) != 2 || a[1].Test.Spec != r.Test.Spec || a[1].Test.Result != TestsShowNothing || a[1].Test.Detail != "The check of its tests found something." {
		t.Fatalf("beside the second change stand %s", mustJSON(t, a))
	}
}

// The checker tries tests on a change for as long as that counts and no release
// has taken it.
func TestTestsWaitWhileTheChangeCounts(t *testing.T) {
	for name, c := range map[string]struct {
		branch string // that the problem's work collects on, or none
		stop   func(w *world, id string)
		waits  bool
	}{
		"nothing happens":        {waits: true, stop: func(*world, string) {}},
		"a person turns it down": {stop: func(w *world, id string) { w.turnsDown(id) }},
		"it conflicts":           {stop: func(w *world, id string) { w.unfits(id, "a1") }},
		"it is merged":           {stop: func(w *world, _ string) { w.write(checkerClaims, merged("a1")) }},
		"it is on the branch":    {branch: "beta", waits: true, stop: func(w *world, _ string) { w.write(checkerClaims, merged("a1")) }},
		"a release takes it": {branch: "beta", stop: func(w *world, _ string) {
			w.write(checkerClaims, merged("a1"))
			w.write(checkerClaims, released("a1", commitOf("c1"), w.now()))
		}},
		"its task is closed":        {stop: func(w *world, _ string) { w.closed("a1") }},
		"other tests are locked":    {stop: func(w *world, _ string) { w.locks("a1", "other") }},
		"others are only published": {waits: true, stop: func(w *world, _ string) { w.draft("a1", "other") }},
		"another change passes instead": {stop: func(w *world, id string) {
			w.turnsDown(id)
			w.advance(time.Minute)
			w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", "https://github.com/o/r/pull/8")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			if c.branch != "" {
				w.write(olivia, update("problems/auto", map[string]any{"branch": c.branch}))
			}
			w.closed("a0", "a2")
			w.locked("a1", "one")
			opus, gemini := alicesOpus, oliviasGemini.assistant()
			id := w.finished(opus.claims(), opus.caller(), "a1", seventh)
			spec := w.founds(gemini, id, objecting("a1", "one", "TestSeven")).Test.Spec
			c.stop(w, id)
			w.advance(time.Minute)
			has := func() bool {
				return slices.ContainsFunc(w.waits(), func(cw CardWait) bool { return lastSegment(cw.Spec.Path) == spec && cw.Against != nil })
			}
			for deadline := time.Now().Add(5 * time.Second); has() != c.waits && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
			}
			if has() != c.waits {
				t.Fatalf("it waits: %v", !c.waits)
			}
			// Nobody else brings any then, either.
			f := objecting("a1", "one", "TestEight")
			_, err := w.desk.Read(context.Background(), codex, "auto", id, f)
			if gone := "the change " + id + " doesn't count any more, or a release has taken it, so nobody tries your tests on it: say what you found without them"; err == nil || !c.waits && err.Error() != gone || c.waits && err.Error() == gone {
				t.Fatalf("another agent's: %v", err)
			}
			if f.Spec, f.Files = "", nil; w.founds(codex, id, f).Test != nil {
				t.Fatal("without tests it has some")
			}
		})
	}
}

// turnsDown has the owner turn down a hand-in of problem auto.
func (w *world) turnsDown(id string) {
	w.t.Helper()
	if _, err := w.desk.Reject(context.Background(), as(w.url, asOlivia), "olivia", "auto", id, "It is wrong for 7."); err != nil {
		w.t.Fatal(err)
	}
}

// unfits has the checker find that a hand-in of problem auto conflicts with the
// branch.
func (w *world) unfits(id, task string) {
	w.t.Helper()
	w.write(checkerClaims, create("rejections/"+id+"-conflict", map[string]any{"problem": "auto", "task": task, "handin": id,
		"specHash": str(w.get("handins/"+id), "specHash"), "conflictsWith": commitOf("c2"), "reason": "They conflict in calc/double.go.", "createdAt": stamp(w.now())}))
}

// locks has the writer draft one more version of a task's tests, and the owner
// lock it.
func (w *world) locks(task, id string) {
	w.t.Helper()
	w.draft(task, id)
	w.tries(codex, id, "p", "q", "r")
	card := w.checked(task, id, nil)
	hash := str(w.get("cards/"+card), "hash")
	if _, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: hash}}, ""); err != nil {
		w.t.Fatal(err)
	}
}

// The same tests can come up against the next hand-in of a task, after the first
// one stopped fitting in: that is the same change once more. The checker tries
// them on that one.
func TestSameTestsAgainstTheNextChange(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	w.locked("a1", "one")
	opus, gemini := alicesOpus, oliviasGemini.assistant()
	f := objecting("a1", "one", "TestSeven")
	first := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	one := w.founds(gemini, first, f)
	w.triedOn("a1", one.Test.Spec, nil)
	w.unfits(first, "a1")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen))
	w.advance(time.Minute)
	second := w.finished(opus.claims(), opus.caller(), "a1", "https://github.com/o/r/pull/8")
	two := w.founds(gemini, second, f)
	if one.Test.Spec == two.Test.Spec || two.Test.Result != "" {
		t.Fatalf("against the first %+v, against the second %+v", one.Test, two.Test)
	}
	if ws := w.waits(); len(ws) != 1 || ws[0].Against == nil || ws[0].Against.Handin != second {
		t.Fatalf("the checker's work is %+v", ws)
	}
	a, _ := w.readings("a1", second)
	if len(a) != 1 || a[0].Test.Result != "" {
		t.Fatalf("beside the second change stand %s", mustJSON(t, a))
	}
}

// Once a person has locked such tests, they are the task's newest version, and no
// other one has their place: published again, they are there already.
func TestLockedTestsAgainstAChange(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	w.locked("a1", "one")
	opus := alicesOpus
	id := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	f := objecting("a1", "one", "TestSeven")
	spec := w.founds(oliviasGemini.assistant(), id, f).Test.Spec
	publish := func() (Published, error) {
		return w.desk.Publish(ctx, as(w.url, writer), Caller{Agent: "writer", Model: writer.AgentRev}, PublishIn{Problem: "auto", Spec: f.Spec, Files: f.Files})
	}
	card := w.triedOn("a1", spec, nil)
	// It isn't in the lock queue. The problem's owner locks it all the same, by its
	// card, though it was their own agent that brought it, and so sends the change
	// back.
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", card); err != nil || v.State != CardAgainst || v.Writer != "olivia" || v.Yours {
		t.Fatalf("olivia sees %s, by %s, hers: %v, %v", v.State, v.Writer, v.Yours, err)
	}
	if _, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: card, CardHash: str(w.get("cards/"+card), "hash")}}, ""); err != nil {
		t.Fatal(err)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen))
	if ts := taskIn(t, st, "a1"); ts.Spec != spec {
		t.Fatalf("a1's tests are %s", ts.Spec)
	}
	if p, err := publish(); err != nil || p.New || p.Spec != spec {
		t.Fatalf("published again: %+v, %v", p, err)
	}
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", card); err != nil || v.State != CardLocked {
		t.Fatalf("its card is %s, %v", v.State, err)
	}
	// The version before is one that was replaced, as for any other.
	if v := w.newestOf("a1"); v != spec {
		t.Fatalf("a1's newest version is %s", v)
	}
	if ws := w.waits(); len(ws) != 0 {
		t.Fatalf("the checker still has %+v to try", ws)
	}
}

// Another locker than the owner doesn't lock what their own agent brought, and its
// card says so.
func TestLockersLeaveTheirOwnAgentsTests(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	w.locked("a1", "one")
	w.write(olivia, update("problems/auto", map[string]any{"lockers": []any{"olivia", "alice"}}))
	claude := oliviasClaude
	id := w.finished(claude.claims(), claude.caller(), "a1", seventh)
	card := w.triedOn("a1", w.founds(own{"antigravity", "alice", "gemini-neon"}.assistant(), id, objecting("a1", "one", "TestSeven")).Test.Spec, nil)
	for person, c := range map[string]struct {
		claims caller.Claims
		theirs bool
	}{"alice": {asAlice, true}, "olivia": {asOlivia, false}} {
		if v, err := w.desk.Card(context.Background(), as(w.url, c.claims), person, card); err != nil || v.State != CardAgainst || v.Writer != "alice" || v.Yours != c.theirs {
			t.Errorf("%s sees %s, by %s, theirs: %v, %v", person, v.State, v.Writer, v.Yours, err)
		}
	}
}

// objected has an agent object to a1's change on problem auto, whose work collects
// on the branch if there is one, with a test that the change fails, and returns the
// hand-in and the checker's card on that test.
func (w *world) objected(branch string) (handin, card string) {
	w.t.Helper()
	if branch != "" {
		w.write(olivia, update("problems/auto", map[string]any{"branch": branch}))
	}
	w.closed("a0", "a2")
	w.locked("a1", "one")
	handin = w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	r := w.founds(oliviasGemini.assistant(), handin, objecting("a1", "one", "TestSeven"))
	return handin, w.triedOn("a1", r.Test.Spec, nil)
}

// yes is olivia's to a card of problem auto, for as her client.
func (w *world) yes(as Client, cards ...string) (Confirmed, error) {
	w.t.Helper()
	var cs []Confirmation
	for _, c := range cards {
		cs = append(cs, Confirmation{Card: c, CardHash: str(w.get("cards/"+c), "hash")})
	}
	return w.desk.Confirm(context.Background(), as, "olivia", "auto", cs, "")
}

// holds has the checker write down what problem auto's branch holds.
func (w *world) holds(changes ...BranchChange) {
	w.t.Helper()
	ctx, d := context.Background(), &Desk{Data: as(w.url, checkerClaims)}
	was, err := d.LastBranch(ctx, "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	if err := d.WriteBranch(ctx, was, Branch{Problem: "auto", Branch: "beta", Commit: commitOf("d4"), Into: commitOf("e0"),
		Changes: append([]BranchChange{}, changes...), Releases: w.releases, At: w.now()}); err != nil {
		w.t.Fatal(err)
	}
}

const failsTests = "It fails tests that an agent brought with its objection: It is wrong for 7."

// To lock tests that an agent brought against a change turns the change down, for
// what the agent said, and puts its task back on the desk, wherever the change is by
// then. If it had stopped counting before, the lock goes alone.
func TestLockSendsTheChangeBack(t *testing.T) {
	onBranch := func(w *world, id string) {
		w.write(checkerClaims, merged("a1"))
		w.holds(BranchChange{Task: "a1", Handin: id, Head: passedHead})
	}
	for name, c := range map[string]struct {
		branch string
		before func(w *world, id string)
		down   bool // what the lock turns down
	}{
		"it waits for its merge":  {down: true},
		"it waits for the branch": {branch: "beta", down: true},
		"it is on the branch":     {branch: "beta", before: onBranch, down: true},
		"it conflicts":            {before: func(w *world, id string) { w.unfits(id, "a1") }},
		"a person turned it down": {before: func(w *world, id string) { w.turnsDown(id) }},
		"and its task isn't open yet": {branch: "beta", before: func(w *world, id string) {
			onBranch(w, id)
			w.turnsDown(id)
			w.write(checkerClaims, merged("a1"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			ctx := context.Background()
			id, card := w.objected(c.branch)
			if c.before != nil {
				c.before(w, id)
			}
			before := w.docs("rejections", "auto")
			w.advance(time.Minute)
			var want []TurnedDown
			if c.down {
				want = []TurnedDown{{Handin: id, Problem: "auto", Task: "a1", Patch: seventh, Rejected: Rejected{By: "olivia", Reason: failsTests, At: w.now()}}}
			}
			out, err := w.yes(as(w.url, asOlivia), card)
			if err != nil || !sameJSON(out, Confirmed{Locks: []string{"locks/" + card + "-" + lockerID("olivia")}, TurnedDown: want}) {
				t.Fatalf("it wrote %s, %v; want %s turned down", mustJSON(t, out), err, mustJSON(t, want))
			}
			after := w.docs("rejections", "auto")
			if len(after) != len(before)+len(want) {
				t.Fatalf("there are %d rejections, and there were %d", len(after), len(before))
			}
			if c.down {
				no := w.get("rejections/" + id)
				checkSchema(t, "rejections", no)
				if !reflect.DeepEqual(no, map[string]any{"problem": "auto", "task": "a1", "handin": id, "specHash": str(w.get("handins/"+id), "specHash"),
					"by": "olivia", "reason": failsTests, "createdAt": stamp(w.now())}) {
					t.Fatalf("the change is turned down as %v", no)
				}
			}
			ts := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen)), "a1")
			if ts.Status != "open" || ts.Spec != str(w.get("cards/"+card), "spec") || ts.Attempts[0].Rejected == nil {
				t.Fatalf("a1 is %s", mustJSON(t, ts))
			}

			// Nobody starts from the branch while the change is still on it.
			opus := alicesOpus.caller()
			if b, _ := w.desk.LastBranch(ctx, "auto"); b != nil {
				if l, err := w.desk.Next(ctx, opus, "auto"); err == nil || !strings.HasSuffix(err.Error(), "1 waits until its last change, which doesn't count any more, is off the branch") {
					t.Fatalf("opus gets %+v, %v", l, err)
				}
				w.holds()
			}
			// Then it goes out again, with the test, and with why the last one failed.
			l, err := w.desk.Next(ctx, opus, "auto")
			if err != nil || l.Task != "a1" || l.SpecHash != ts.SpecHash {
				t.Fatalf("opus gets %+v, %v", l, err)
			}
			b, err := w.desk.Brief(ctx, as(w.url, alicesOpus.claims()), "auto", "a1")
			if err != nil {
				t.Fatal(err)
			}
			why := map[bool]string{true: "\nTurned down in review, though each passed every check:\n- " + seventh + ": " + failsTests + "\n",
				false: seventh}[c.down]
			if text := b.Render(); !strings.Contains(text, why) || !strings.Contains(text, "Must pass: ./calc: TestDouble, TestSeven\n") {
				t.Fatalf("its brief doesn't say %q:\n%s", why, text)
			}
			wb, err := w.desk.WriterBrief(ctx, as(w.url, asOlivia), "auto", "a1")
			if err != nil || len(wb.Rejected) != 1 || wb.Rejected[0].Handin != id {
				t.Fatalf("whoever writes the next tests hears of %+v, %v", wb.Rejected, err)
			}
			if _, err := w.yes(as(w.url, asOlivia), card); err != nil {
				t.Fatalf("locked again: %v", err)
			}
		})
	}
}

// Where a lock on such tests would lose work, the desk refuses it, and writes
// nothing.
func TestLockWouldLoseWork(t *testing.T) {
	for name, c := range map[string]struct {
		branch string
		before func(w *world, id string) string // what comes to a1 after the objection: it returns what the desk says, up to the card's name and after it
	}{
		"it is merged": {before: func(w *world, _ string) string {
			w.write(checkerClaims, merged("a1"))
			return "the work on task a1 is on the main branch already: add an item for what the tests on card CARD show"
		}},
		"a release took it": {branch: "beta", before: func(w *world, _ string) string {
			w.write(checkerClaims, merged("a1"))
			w.write(checkerClaims, released("a1", commitOf("c1"), w.now()))
			return "the work on task a1 is on the main branch already: add an item for what the tests on card CARD show"
		}},
		"its task is closed": {before: func(w *world, _ string) string {
			w.closed("a1")
			return "task a1 is closed, so nobody makes another change for it: open it again first, or leave card CARD"
		}},
		"another change passed": {before: func(w *world, id string) string {
			w.unfits(id, "a1")
			w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen))
			w.advance(time.Minute)
			next := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", "https://github.com/o/r/pull/8")
			return "another change has passed for task a1 since, hand-in " + next + ", and nobody has tried the tests on card CARD with it: turn that one down first, if it is wrong as well"
		}},
		"other tests are locked": {before: func(w *world, _ string) string {
			w.locks("a1", "other")
			return "card CARD is out of date: task a1 has a newer spec, or the spec a newer card; read the queue again"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			id, card := w.objected(c.branch)
			want := strings.ReplaceAll(c.before(w, id), "CARD", card)
			locks, noes, was := len(w.docs("locks", "auto")), len(w.docs("rejections", "auto")), w.get("tasks/a1")
			w.advance(time.Minute)
			if out, err := w.yes(as(w.url, asOlivia), card); err == nil || err.Error() != want || !reflect.DeepEqual(out, Confirmed{}) {
				t.Fatalf("locked: %+v, %v; want %q", out, err, want)
			}
			if l, n := len(w.docs("locks", "auto")), len(w.docs("rejections", "auto")); l != locks || n != noes || !reflect.DeepEqual(w.get("tasks/a1"), was) {
				t.Fatalf("there are %d locks and %d rejections, and there were %d and %d; a1 is %v", l, n, locks, noes, w.get("tasks/a1"))
			}
		})
	}
}

// Two people, or two calls, can be at it at once. What one has written, the other
// leaves out.
func TestLockMeetsAnother(t *testing.T) {
	w := itemWorld(t)
	id, card := w.objected("")
	meets := func(do func()) Client {
		once, c := false, as(w.url, asOlivia)
		c.HTTP = &http.Client{Transport: &tap{refuse: func(r *http.Request, _ []byte) bool {
			if r.URL.Path == "/v1/batch" && !once {
				once = true
				do()
			}
			return false
		}}}
		return c
	}
	out, err := w.yes(meets(func() { w.turnsDown(id) }), card)
	if err != nil || len(out.Locks) != 1 || out.Already != nil || len(out.TurnedDown) != 0 {
		t.Fatalf("the change turned down a moment before: %+v, %v", out, err)
	}
	if no := w.get("rejections/" + id); str(no, "reason") != "It is wrong for 7." {
		t.Fatalf("it is turned down as %v", no)
	}

	w = itemWorld(t)
	id, card = w.objected("")
	out, err = w.yes(meets(func() {
		if _, err := w.yes(as(w.url, asOlivia), card); err != nil {
			t.Error(err)
		}
	}), card)
	if err != nil || len(out.Locks) != 0 || !slices.Equal(out.Already, []string{card}) || len(out.TurnedDown) != 0 {
		t.Fatalf("both written a moment before: %+v, %v", out, err)
	}
	if n := len(w.docs("rejections", "auto")); n != 1 || str(w.get("rejections/"+id), "reason") != failsTests {
		t.Fatalf("%d rejections", n)
	}
}

// If the desk can't open the task any more, the lock stands, and the checker opens
// it later.
func TestLockWithoutTheTask(t *testing.T) {
	w := itemWorld(t)
	id, card := w.objected("beta")
	w.write(checkerClaims, merged("a1"))
	w.holds(BranchChange{Task: "a1", Handin: id, Head: passedHead})
	d := w.desk
	w.desk = w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
		return r.URL.Path == "/v1/batch" && strings.Contains(string(body), `"tasks/a1"`)
	}})
	out, err := w.yes(as(w.url, asOlivia), card)
	w.desk = d
	if err != nil || len(out.TurnedDown) != 1 || str(w.get("tasks/a1"), "status") != "done" {
		t.Fatalf("%+v, %v, and a1 is %v", out, err, w.get("tasks/a1"))
	}
	// What the checker goes by has the change, as one that is out of date.
	var got []string
	hs, err := (&Desk{Data: as(w.url, checkerClaims)}).Collected(context.Background(), "auto", w.now())
	for _, h := range hs {
		got = append(got, fmt.Sprintf("%s %v %v", lastSegment(h.Handin.Path), h.Outdated, h.Rejected != nil))
	}
	if err != nil || !slices.Equal(got, []string{id + " true true"}) {
		t.Fatalf("the checker goes by %q, %v", got, err)
	}
}

// Only one version of a task's tests can be the newest, so one call locks one.
func TestLockOneOfTwo(t *testing.T) {
	w := itemWorld(t)
	id, card := w.objected("")
	w.advance(time.Minute)
	w.draft("a1", "other")
	w.tries(codex, "other", "p", "q", "r")
	other := w.checked("a1", "other", nil)
	if out, err := w.yes(as(w.url, asOlivia), card, other); err == nil || err.Error() != "cards "+card+" and "+other+" are both on tests for task a1: lock one of them" {
		t.Fatalf("both locked: %+v, %v", out, err)
	}
	if n := len(w.docs("rejections", "auto")); n != 0 || len(w.docs("locks", "auto")) != 1 {
		t.Fatalf("%s is turned down %d times", id, n)
	}
}

// One yes can lock tests against the changes of several tasks. Each change goes back
// for what the agent said that brought those tests, as much of it as fits. One that
// doesn't count any more isn't turned down again, whatever the other's does.
func TestLockAgainstTwoChanges(t *testing.T) {
	for name, before := range map[string]bool{"both count": false, "one was turned down before": true} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			w.closed("a0")
			w.locked("a1", "one")
			w.locked("a2", "two")
			opus, gemini := alicesOpus, oliviasGemini.assistant()
			first := w.finished(opus.claims(), opus.caller(), "a1", seventh)
			second := w.finished(opus.claims(), opus.caller(), "a2", "https://github.com/o/r/pull/8")

			// Somebody else's objection to the first came with a test that shows nothing.
			f := objecting("a1", "one", "TestEight")
			f.Says = "It is wrong for 8."
			w.triedOn("a1", w.founds(codex, first, f).Test.Spec, func(c *problems.Card) {
				c.Against.Fails, c.Against.Gate, c.Against.Tests = false, "", nil
				blocked(c, problems.FindShowsNothing, "The change passes them.")
			})
			w.advance(time.Minute)
			f = objecting("a1", "one", "TestSeven")
			f.Says = strings.TrimSpace(strings.Repeat("It is wrong for 7. ", 52))
			one := w.triedOn("a1", w.founds(gemini, first, f).Test.Spec, nil)
			two := w.triedOn("a2", w.founds(gemini, second, objecting("a2", "two", "TestSeven")).Test.Spec, nil)

			why := "It fails tests that an agent brought with its objection: " + f.Says
			if len(f.Says) > MaxNoteText || len(why) <= maxWhy {
				t.Fatalf("the objection has %d characters, and the reason %d", len(f.Says), len(why))
			}
			want := []string{"a1 " + first + ": " + why[:maxWhy-1] + "…", "a2 " + second + ": " + failsTests}
			if before {
				w.turnsDown(first)
				want = want[1:]
			}
			w.advance(time.Minute)
			out, err := w.yes(as(w.url, asOlivia), one, two)
			var got []string
			for _, d := range out.TurnedDown {
				got = append(got, d.Task+" "+d.Handin+": "+d.Reason)
			}
			if err != nil || len(out.Locks) != 2 || !slices.Equal(got, want) {
				t.Fatalf("%d locks, %v, and turned down are %q, want %q", len(out.Locks), err, got, want)
			}
			w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", func(st Status) bool {
				return taskIn(t, st, "a1").State == StateOpen && taskIn(t, st, "a2").State == StateOpen
			})
		})
	}
}

// Whoever wrote a part of the tests leaves the change to others: who wrote those
// that the last change passed, and who added the one that it fails. Its maker may
// try again, and whoever reads the next change is said to have written a part.
func TestWritersOfAPartLeaveTheChange(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	_, card := w.objected("")
	w.advance(time.Minute)
	if _, err := w.yes(as(w.url, asOlivia), card); err != nil {
		t.Fatal(err)
	}
	w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateOpen))
	const none = "of its open tasks, 1 has tests that you or your person wrote, so somebody else makes its change"
	for _, c := range []Caller{{Agent: writer.Sub, Model: writer.AgentRev}, oliviasGemini.caller()} {
		if l, err := w.desk.Next(ctx, c, "auto"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), none) {
			t.Errorf("%s gets %+v, %v; want %q", c, l, err, none)
		}
	}
	// The owner's other agent may, as with any tests that the owner's agents wrote.
	if l, err := w.desk.Next(ctx, oliviasClaude.caller(), "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("the owner's other agent gets %+v, %v", l, err)
	}
	if _, err := w.desk.Release(ctx, oliviasClaude.caller(), "a1", WhyOther, "", 0); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Minute)
	bobs := own{"codex", "bob", "gpt-5.1"}
	next := w.finished(bobs.claims(), bobs.caller(), "a1", "https://github.com/o/r/pull/8")
	for a, wrote := range map[Assistant]bool{{Agent: writer.Sub, Model: writer.AgentRev}: true, oliviasGemini.assistant(): true, alicesOpus.assistant(): false} {
		if r := w.founds(a, next, Found{Says: "Fine now."}); r.WroteTests != wrote {
			t.Errorf("%s wrote a part of the tests: %v, want %v", a.Agent, r.WroteTests, wrote)
		}
	}
}

// newestOf is the newest version of the tests of a task of problem auto.
func (w *world) newestOf(task string) string {
	w.t.Helper()
	b, err := w.desk.board(context.Background(), problem{id: "auto"})
	if err != nil {
		w.t.Fatal(err)
	}
	return lastSegment(b.newest[task].Path)
}

// What the desk refuses along with an objection, it doesn't write, and the
// objection neither: the agent can say it again without.
func TestTestsRefused(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0")
	w.locked("a1", "one")
	w.locked("a2", "two")
	opus, gemini := alicesOpus, oliviasGemini.assistant()
	id := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	good := objecting("a1", "one", "TestSeven")
	with := func(change func(*Found)) Found {
		f := good
		f.Files = map[string]string{}
		for k, v := range good.Files {
			f.Files[k] = v
		}
		change(&f)
		return f
	}
	other, files := adding(specBody("auto", "a2")+"# two\n", "TestSeven")
	elsewhere, _ := adding(specBody("pub", "a1")+"# one\n", "TestSeven")
	w.write(writer, create("specs/three", map[string]any{"problem": "auto", "task": "a2", "hash": sum(other), "body": other, "files": files,
		"agent": writer.Sub, "model": writer.AgentRev}))
	for name, c := range map[string]struct {
		f    Found
		want string
	}{
		"no objection": {with(func(f *Found) { f.Objects = false }), "tests show what is wrong with a change: bring them with an objection, or leave them out"},
		"files alone":  {with(func(f *Found) { f.Spec = "" }), "the spec is missing: bring the task's spec file as you got it, with your tests added, and every test file that it names"},
		"a file missing": {with(func(f *Found) { delete(f.Files, "tests/testseven_test.go") }),
			"locked test tests/testseven_test.go is missing"},
		"another task's":    {with(func(f *Found) { f.Spec, f.Files = other, files }), "the spec is for task a2 of problem auto, and the change " + id + " is for task a1 of problem auto"},
		"another problem's": {with(func(f *Found) { f.Spec = elsewhere }), "the spec is for task a1 of problem pub, and the change " + id + " is for task a1 of problem auto"},
		"more than tests": {with(func(f *Found) {
			f.Spec = bringing(f.Spec, "calc/run.sh")
			f.Files["tests/more"] = lockedTest
		}), "the rules wouldn't lock it: problem auto's rules lock test files (*_test.go, or *.test.ts and its like) and what is in a testdata directory, and nothing else, and this version also brings calc/run.sh; put what its tests need in a test file or under testdata/"},
		"another version": {with(func(f *Found) { f.Spec = strings.Replace(f.Spec, "Double(n) is 2n.", "Double(n) is n + n.", 1) }),
			"the spec has to be the one that the change passed (one), with tests added: it changes more than it adds: clause twice has to stay in spec.brief.doneWhen, with the tests that it names"},
		"nothing added": {with(func(f *Found) { f.Spec, f.Files = specBody("auto", "a1")+"# one\n# more\n", testFiles() }),
			"the spec has to be the one that the change passed (one), with tests added: it changes more than it adds: it brings no test file that the version it adds to doesn't have"},
		"a name that another task's tests have": {with(func(f *Found) { f.Spec = strings.Replace(f.Spec, "calc/testseven_test.go", "calc/seven_test.go", 1) }),
			"its tests can't be there together with another task's: those of a2 declare TestSeven in calc too, and Go builds no package that has a name twice. " +
				"Name each test file after its task, and begin the names of what it declares with the task's too"},
	} {
		if r, err := w.desk.Read(ctx, gemini, "auto", id, c.f); err == nil || !strings.HasSuffix(err.Error(), c.want) || !reflect.DeepEqual(r, Reading{}) {
			t.Errorf("%s: %+v, %v; want %q", name, r, err, c.want)
		}
	}
	if n, m := len(w.docs("specs", "auto")), len(w.docs("readings", "auto")); n != 3 || m != 0 {
		t.Fatalf("the desk keeps %d versions and %d readings", n, m)
	}
	// Two bring the same tests at the same moment. The later one can still object.
	w.write(deskClaims, create("specs/"+againstID(id, good.Spec), map[string]any{"problem": "auto", "task": "a1", "hash": sum(good.Spec), "body": good.Spec,
		"files": good.Files, "agent": codex.Agent, "model": codex.Model, "writer": "bob", "against": id, "adds": "one", "createdAt": stamp(w.now())}))
	if _, err := w.desk.Read(ctx, gemini, "auto", id, good); err == nil || err.Error() != "another agent brought these very tests against "+id+" a moment ago: say what you found without them" {
		t.Fatalf("the same tests as another agent's: %v", err)
	}
	w.founds(gemini, id, Found{Says: good.Says, Objects: true})
}

// Where people lock the tests, they judge the changes too.
func TestNoTestsWherePeopleLock(t *testing.T) {
	w := newWorld(t)
	l := w.next(alice)
	id := w.passed(l, seventh)
	f := objecting("a1", "one", "TestSeven")
	f.Spec, f.Files = adding(specBody("p1", l.Task), "TestSeven")
	if _, err := w.desk.Read(context.Background(), codex, "p1", id, f); err == nil || err.Error() != "people lock problem p1's tests, and read its changes: say what you found without tests" {
		t.Fatalf("tests on p1: %v", err)
	}
}

// Over MCP, an agent needs the scope for writing tests to bring some. Without it,
// it can still object.
func TestReadToolTakesTests(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	w.locked("a1", "one")
	url := w.mcpURL()
	id := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	f := objecting("a1", "one", "TestSeven")
	in := ReadIn{Problem: "auto", Handin: id, Says: f.Says, Objects: true, Spec: f.Spec, Files: f.Files}
	reads := oliviasGemini.claims()
	reads.Scope = "problems:read problems:review"
	gemini := connect(t, url, &reads)
	refused(t, gemini, ToolRead, in, "agent client:antigravity:olivia needs the desk scope, or problems:read and problems:spec, to publish a spec")
	in.Spec = "" // files alone
	refused(t, gemini, ToolRead, in, "agent client:antigravity:olivia needs the desk scope, or problems:read and problems:spec, to publish a spec")
	var r Reading
	in.Spec, in.Files = "", nil
	must(t, gemini, ToolRead, in, &r)
	if r.Test != nil || !r.Objects {
		t.Fatalf("without tests it is %s", mustJSON(t, r))
	}
	codexs := caller.Claims{Sub: codex.Agent, Kind: "agent", AgentRev: codex.Model, ActOnBehalf: codex.Person, Scope: "desk", Hops: 1}
	in.Spec, in.Files = f.Spec, f.Files
	must(t, connect(t, url, &codexs), ToolRead, in, &r)
	if r.Test == nil || r.Test.Spec != id+"-"+sum(f.Spec)[:16] || r.Test.Result != "" {
		t.Fatalf("with tests it is %s", mustJSON(t, r))
	}
}
