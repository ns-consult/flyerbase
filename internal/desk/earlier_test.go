package desk

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

func patchOf(name string) string {
	return "diff --git a/calc/calc.go b/calc/calc.go\n+" + name + "\n"
}

// fakes has an assistant attack a spec with a fake for each name, whose
// patch is its own, or for again=stub, stub's.
func (w *world) fakes(a Assistant, spec string, names ...string) problems.AttackRecord {
	w.t.Helper()
	var atk problems.Attack
	for _, n := range names {
		name, of, same := strings.Cut(n, "=")
		if !same {
			of = name
		}
		atk.Fakes = append(atk.Fakes, problems.AttackFake{Name: name, Kind: problems.FakeSpecialCase, Patch: patchOf(of)})
	}
	rec, err := w.attack(a, spec, atk)
	if err != nil {
		w.t.Fatalf("%s attacks %s: %v", a.Agent, spec, err)
	}
	return rec
}

// ran has the checker write a card, later than those before it, that ran
// an attack on a version of t2's spec. It says of each of the attack's
// fakes, in turn, that it passes, is caught, is caught by others' tests
// only, or is untested.
func (w *world) ran(spec, body string, rec problems.AttackRecord, says ...string) string {
	w.t.Helper()
	atk, err := rec.Open()
	if err != nil {
		w.t.Fatal(err)
	}
	c := covering(testCard("p1", "t2", body, !slices.Contains(says, "passes"), problems.RiskLow), rec)
	for i, how := range says {
		f := problems.FakeCheck{Name: atk.Fakes[i].Name, Attack: rec.ID, Patch: sum(atk.Fakes[i].Patch)}
		switch how {
		case "caught":
			f.Caught, f.Gate = true, problems.GateMustPass
		case "others":
			f.Caught, f.Gate = true, problems.GateKeepPassing
		case "untested":
			f.Untested, f.Gate = true, problems.GateApply
		case "passes":
		default:
			w.t.Fatalf("a fake that is %q", how)
		}
		c.Fakes = append(c.Fakes, f)
	}
	w.advance(time.Minute)
	path, _ := w.card(c, spec, w.now())
	return lastSegment(path)
}

// version publishes a new version of t2's spec and returns its body.
func (w *world) version(id string) string {
	w.t.Helper()
	body := specBody("p1", "t2") + "# " + id + "\n"
	w.spec("p1", "t2", id, body)
	return body
}

// A new version of a spec comes with the fakes it has to catch: those that
// got past the versions before it, as their newest cards say, and those
// that no card ran. The newest version's come first, the same change comes
// once, and there are no more than an attack holds.
func TestReviewGivesEarlierFakes(t *testing.T) {
	w := attackWorld(t)
	review := func(c Client) (Review, error) {
		return w.desk.ReviewNext(context.Background(), c, alicesAssistant, "p1", "s-t4", "s-t5", "s-t7")
	}
	fake := func(name, patch, gate string, rec problems.AttackRecord) FakePatch {
		return FakePatch{Name: name, Attack: rec.ID, Kind: problems.FakeSpecialCase, Gate: gate, Patch: patchOf(patch), SHA256: sum(patchOf(patch))}
	}
	wants := func(spec string, want ...FakePatch) {
		t.Helper()
		if r, err := review(as(w.url, deskClaims)); err != nil || r.Spec != spec || !slices.Equal(r.Earlier, want) {
			t.Fatalf("the review of %s gives %+v, %v; want %+v on %s", r.Spec, r.Earlier, err, want, spec)
		}
	}
	wants("s-t2")

	w.fakes(bobsAssistant, "s-t4", "another-tasks")
	one := w.fakes(bobsAssistant, "s-t2", "open", "shut", "others", "unbuilt")
	w.ran("s-t2", specBody("p1", "t2"), one, "passes", "passes", "passes", "passes")
	w.ran("s-t2", specBody("p1", "t2"), one, "passes", "caught", "others", "untested")
	two := w.version("s-t2b")
	open, others := fake("open", "open", "", one), fake("others", "others", problems.GateKeepPassing, one)
	wants("s-t2b", open, others)

	// Bob's attack has a card, and alice's came after it.
	bobs := w.fakes(bobsAssistant, "s-t2b", "again=open", "shut")
	w.ran("s-t2b", two, bobs, "passes", "caught")
	alices := w.fakes(alicesAssistant, "s-t2b", "new", "same=open", "newer")
	w.version("s-t2c")
	again, fresh, newer := fake("again", "open", "", bobs), fake("new", "new", "", alices), fake("newer", "newer", "", alices)
	wants("s-t2c", again, fresh, newer, others)

	// Whoever may not read an attack gets the review without its fakes. One
	// that can't be read for now is another matter.
	through := func(attack string, answer int) (Review, error) {
		c := as(w.url, deskClaims)
		c.HTTP = &http.Client{Transport: &tap{refuse: func(r *http.Request, _ []byte) bool { return strings.Contains(r.URL.Path, "/attacks/"+attack) }, answer: answer}}
		return review(c)
	}
	for _, answer := range []int{http.StatusForbidden, http.StatusNotFound} {
		if r, err := through("", answer); err != nil || r.Spec != "s-t2c" || r.Earlier != nil {
			t.Errorf("the attacks answer %d: %+v, %v", answer, r, err)
		}
	}
	for _, rec := range []problems.AttackRecord{bobs, alices} {
		if r, err := through(rec.ID, http.StatusServiceUnavailable); status(err) != http.StatusServiceUnavailable {
			t.Errorf("attack %s can't be read: %+v, %v", rec.ID, r, err)
		}
	}

	// An attack that doesn't match its hash holds nothing up, whether a
	// card ran it or not.
	w.write(deskClaims, create("attacks/s-t2c-broken", map[string]any{"problem": "p1", "task": "t2", "spec": "s-t2c",
		"specHash": sum(specBody("p1", "t2") + "# s-t2c\n"), "assistant": "house2", "model": "gpt-5.1", "body": "{}", "hash": sum("something else")}))
	last := w.fakes(bobsAssistant, "s-t2c", "x", "y", "z")
	w.version("s-t2d")
	x, y, z := fake("x", "x", "", last), fake("y", "y", "", last), fake("z", "z", "", last)
	wants("s-t2d", x, y, z, again, fresh, newer)
	c := testCard("p1", "t2", specBody("p1", "t2")+"# s-t2c\n", false, problems.RiskLow)
	c.Fakes = []problems.FakeCheck{{Name: "stub", Attack: "s-t2c-broken", Patch: sum("stub")}}
	w.card(covering(c, last), "s-t2c", w.now())
	wants("s-t2d", again, fresh, newer, others)
}

// The brief shows the fakes that a spec has to catch, up to a size.
func TestRenderEarlierFakes(t *testing.T) {
	const has, long = "which this one has to catch:\n", "(its patch is too long to show here)\n"
	r := Review{Spec: "s-t2b"}
	if brief := r.Render(); strings.Contains(brief, has) {
		t.Errorf("a first version:\n%s", brief)
	}
	r.Earlier = []FakePatch{
		{Name: "one", Kind: problems.FakeStub, Patch: strings.Repeat("1", maxEarlier-10)},
		{Name: "two", Kind: problems.FakeOther, Patch: strings.Repeat("2", 11)},
		{Name: "three", Kind: problems.FakeOther, Patch: strings.Repeat("3", 9) + "\n"},
	}
	brief := r.Render()
	for _, want := range []string{
		"\nFake one (stub), written for an earlier version of this spec, " + has + r.Earlier[0].Patch + "\n\nFake two",
		"\nFake two (other), written for an earlier version of this spec, " + has + long + "\nFake three",
		"\nFake three (other), written for an earlier version of this spec, " + has + "333333333\n",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %.90q", want)
		}
	}
}

// A card says what became of the fakes that got past the versions of its
// spec before it, each by its patch, in the queue and on its own.
func TestCardSaysWhatBecameOfEarlierFakes(t *testing.T) {
	w := attackWorld(t)
	wants := func(card string, inQueue bool, want ...EarlierFake) {
		t.Helper()
		v, err := w.desk.Card(context.Background(), as(w.url, asBob), "bob", card)
		if err != nil || !slices.Equal(v.Earlier, want) {
			t.Errorf("card %s: %+v, %v; want %+v", card, v.Earlier, err, want)
		}
		if e := entry(w.queue(asBob, "bob"), "t2"); inQueue && (e.Card != card || !slices.Equal(e.Earlier, want)) {
			t.Errorf("the queue's %+v; want card %s with %+v", e, card, want)
		}
	}

	// Its newest card is what counts of each version.
	one := w.fakes(bobsAssistant, "s-t2", "a", "b", "c", "d", "shut")
	w.ran("s-t2", specBody("p1", "t2"), one, "caught", "caught", "caught", "caught", "passes")
	first := w.ran("s-t2", specBody("p1", "t2"), one, "passes", "passes", "others", "passes", "caught")
	wants(first, true)

	body := w.version("s-t2b")
	if e := entry(w.queue(asBob, "bob"), "t2"); e.State != CardUnchecked || e.Earlier != nil {
		t.Errorf("a version that waits for its card: %+v", e)
	}
	second := w.ran("s-t2b", body, w.fakes(bobsAssistant, "s-t2b", "again=a", "b", "c", "shut"), "caught", "untested", "others", "passes")
	of2 := []EarlierFake{{"a", "s-t2", EarlierCaught}, {"b", "s-t2", EarlierUntested}, {"c", "s-t2", EarlierPasses}, {"d", "s-t2", EarlierUntested}}
	wants(second, true, of2...)

	// The version in between has no card.
	w.version("s-t2c")
	body = w.version("s-t2d")
	third := w.ran("s-t2d", body, w.fakes(bobsAssistant, "s-t2d", "shut", "c", "a"), "caught", "passes", "passes")
	wants(third, true, EarlierFake{"c", "s-t2b", EarlierPasses}, EarlierFake{"shut", "s-t2b", EarlierCaught},
		EarlierFake{"a", "s-t2", EarlierPasses}, EarlierFake{"b", "s-t2", EarlierUntested}, EarlierFake{"d", "s-t2", EarlierUntested})
	wants(second, false, of2...)
	wants(first, false)

	for _, task := range []string{"t4", "t5", "t6"} {
		if e := entry(w.queue(asBob, "bob"), task); e.Card == "" || e.Earlier != nil {
			t.Errorf("%s has had one version: %+v", task, e)
		}
	}
}
