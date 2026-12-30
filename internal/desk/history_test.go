package desk

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// A task's history has every version of its tests with the attacks on it, and follows
// each wrong fix that got past one to the version that catches it.
func TestHistory(t *testing.T) {
	w := attackWorld(t)
	read := func(c Client) (History, error) { return w.desk.History(context.Background(), c, "p1", "t2") }
	one := w.fakes(bobsAssistant, "s-t2", "open", "shut", "others", "back")
	h, err := read(as(w.url, deskClaims))
	if err != nil || len(h.Versions) != 1 || len(h.Versions[0].Attacks) != 1 {
		t.Fatalf("%+v, %v", h, err)
	}
	if f := h.Versions[0].Attacks[0].Fakes[0]; f.Then != fakeWaits || f.Now != "" || h.Versions[0].Card != "" {
		t.Errorf("before the checker's card: %+v", f)
	}
	w.ran("s-t2", specBody("p1", "t2"), one, "passes", "caught", "others", "passes")

	// The next version reworks the test, adds one, and says so in a clause.
	const second = "package calc\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) { t.Log(2) }\n\nfunc TestDoubleOfNothing(t *testing.T) {}\n"
	body := strings.NewReplacer(sum(lockedTest), sum(second), "[TestDouble]", "[TestDouble, TestDoubleOfNothing]",
		"  allowedPaths", "    - id: nothing\n      text: Double(0) is 0.\n  allowedPaths").Replace(specBody("p1", "t2"))
	w.write(drafter, create("specs/s-t2b", map[string]any{"problem": "p1", "task": "t2", "hash": sum(body), "agent": "drafter",
		"model": drafter.AgentRev, "body": body, "files": map[string]any{"tests/double_test.go": second}, "says": "Nothing doubled is nothing."}))
	two, err := w.attack(bobsAssistant, "s-t2b", problems.Attack{Fakes: []problems.AttackFake{{Name: "new", Kind: problems.FakeStub, Wrong: "It loses the sign.", Patch: patchOf("new")}}})
	if err != nil {
		t.Fatal(err)
	}
	card := w.ran("s-t2b", body, two, "passes", "caught", "caught", "passes")

	if h, err = read(as(w.url, deskClaims)); err != nil || len(h.Versions) != 2 {
		t.Fatalf("%+v, %v", h, err)
	}
	v := h.Versions[1]
	if v.Says != "Nothing doubled is nothing." || h.Versions[0].Says != "" {
		t.Errorf("the versions say %q and %q", h.Versions[0].Says, v.Says)
	}
	if v.Spec != "s-t2b" || v.Card != card || v.State != CardBlocked || v.Agent != "drafter" || v.Tests != 2 || !reflect.DeepEqual(v.Added, []string{"TestDoubleOfNothing"}) ||
		!reflect.DeepEqual(v.Changed, []string{"TestDouble"}) || v.Dropped != nil || !reflect.DeepEqual(v.Clauses, []string{"Double(0) is 0."}) || v.Shared {
		t.Errorf("the second version: %+v", v)
	}
	if first := h.Versions[0]; first.Tests != 1 || first.Added != nil || first.Clauses != nil || first.State != CardSuperseded {
		t.Errorf("the first version: %+v", first)
	}
	// open, others and back got past the first one. The second one runs them again.
	by := map[string]TriedFake{}
	for _, v := range h.Versions {
		for _, a := range v.Attacks {
			for _, f := range a.Fakes {
				f.Patch, f.Kind = "", ""
				by[f.Name] = f
			}
		}
	}
	want := map[string]TriedFake{
		"open":   {Name: "open", Then: EarlierPasses, Now: EarlierCaught, CaughtBy: "s-t2b"},
		"shut":   {Name: "shut", Then: EarlierCaught},
		"others": {Name: "others", Then: EarlierPasses, Now: EarlierCaught, CaughtBy: "s-t2b"},
		"back":   {Name: "back", Then: EarlierPasses, Now: EarlierPasses},
		"new":    {Name: "new", Wrong: "It loses the sign.", Then: EarlierPasses},
	}
	if !reflect.DeepEqual(by, want) {
		t.Errorf("the wrong fixes: %+v; want %+v", by, want)
	}

	// The log of all of the problem's attacks says the same, and has only t2.
	log, err := w.desk.Attacks(context.Background(), as(w.url, deskClaims), "p1")
	if err != nil || len(log.Tasks) != 1 || log.Tasks[0].Task != "t2" || log.Tasks[0].Title != h.Title || len(log.Tasks[0].Versions) != 2 {
		t.Fatalf("the log is %s, %v", mustJSON(t, log), err)
	}
	for i, v := range log.Tasks[0].Versions {
		was := h.Versions[i]
		if v.Spec != was.Spec || !v.At.Equal(was.At) || v.Agent != was.Agent || len(v.Attacks) != 1 || !reflect.DeepEqual(v.Attacks[0], was.Attacks[0].short()) {
			t.Errorf("in the log version %d is %s", i, mustJSON(t, v))
		}
	}
	if f := log.Tasks[0].Versions[1].Attacks[0].Fakes[0]; f != (ShortFake{Name: "new", Wrong: "It loses the sign.", Then: EarlierPasses}) {
		t.Errorf("the newest wrong fix is %+v", f)
	}
	if got, err := w.desk.Attacks(context.Background(), as(w.url, caller.Claims{Sub: "mallory"}), "p1"); err == nil {
		t.Errorf("mallory reads %s", mustJSON(t, got))
	}
	if _, err := w.desk.Attacks(context.Background(), as(w.url, deskClaims), "nope"); err == nil {
		t.Error("a problem that isn't there has a log")
	}
	w.write(olivia, update("problems/p1", map[string]any{"visibility": "public"}))
	if got, err := w.desk.Attacks(context.Background(), Client{URL: w.url}, "p1"); err != nil || len(got.Tasks) != 1 {
		t.Errorf("a guest of a public problem reads %s, %v", mustJSON(t, got), err)
	}
	w.write(olivia, update("problems/p1", map[string]any{"visibility": "private"}))

	// Whoever may not read the attacks learns nothing of them here either.
	c := as(w.url, deskClaims)
	c.HTTP = &http.Client{Transport: &tap{refuse: func(r *http.Request, _ []byte) bool { return strings.Contains(r.URL.Path, "/attacks/") }, answer: http.StatusForbidden}}
	if h, err := read(c); err != nil || len(h.Versions) != 2 || h.Versions[0].Attacks != nil {
		t.Errorf("without the attacks: %+v, %v", h, err)
	}
	for _, task := range []string{"nope", ""} {
		if _, err := w.desk.History(context.Background(), as(w.url, deskClaims), "p1", task); err == nil {
			t.Errorf("task %q has a history", task)
		}
	}
}

// A version whose tests read the same, over helpers that don't, says that much.
func TestVersionCompare(t *testing.T) {
	is := func(sum string, names ...string) *versionTests {
		v := &versionTests{tests: map[string]string{}, files: map[string]string{"a_test.go": sum}, clauses: []problems.Clause{{ID: "a", Text: "A."}}}
		for _, n := range names {
			v.tests["./a "+n] = "func"
		}
		return v
	}
	var shared, dropped Version
	shared.compare(is("1", "TestA"), is("2", "TestA"))
	dropped.compare(is("1", "TestA", "TestB"), is("2", "TestA"))
	if !shared.Shared || shared.Clauses != nil || dropped.Shared || !reflect.DeepEqual(dropped.Dropped, []string{"TestB"}) {
		t.Errorf("%+v, %+v", shared, dropped)
	}
}
