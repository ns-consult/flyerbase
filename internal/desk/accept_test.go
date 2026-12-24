package desk

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// passedBy is attackWorld with a card on s-t2 that two fakes alone block:
// stub and special passed every gate, and constant didn't. It returns the
// card's entry in the queue and the two fakes as the entry lists them.
func passedBy(t *testing.T) (*world, QueueCard, []PassingFake) {
	t.Helper()
	w := attackWorld(t)
	rec := w.fakes(bobsAssistant, "s-t2", "stub", "constant", "special")
	w.ran("s-t2", specBody("p1", "t2"), rec, "passes", "caught", "passes")
	return w, entry(w.queue(asOlivia, "olivia"), "t2"), []PassingFake{
		{Name: "stub", Attack: rec.ID, Patch: sum(patchOf("stub"))},
		{Name: "special", Attack: rec.ID, Patch: sum(patchOf("special"))}}
}

// A person can lock a spec that fakes got past, once they opened its test
// files, name each of the fakes and say why they are no reason to wait. The
// lock keeps both, and agents can take the task.
func TestConfirmAcceptsFakes(t *testing.T) {
	w, t2, want := passedBy(t)
	ctx := context.Background()
	if t2.State != CardBlocked || !slices.Equal(t2.Acceptable, want) {
		t.Fatalf("t2 %+v, want it blocked by %+v", t2, want)
	}
	v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", t2.Card)
	if err != nil || !slices.Equal(v.Acceptable, want) || len(v.FakePatches) != 2 || v.FakePatches[0].SHA256 != want[0].Patch || v.FakePatches[1].SHA256 != want[1].Patch {
		t.Fatalf("t2's card %+v, %v", v, err)
	}

	stub, special, why := want[0].Patch, want[1].Patch, "a review sees both at once"+strings.Repeat("é", maxWhy-26)
	confirm := func(cs ...Confirmation) (Confirmed, error) {
		return w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", cs, "")
	}
	yes := func(why string, opened []string, accepted ...string) Confirmation {
		return Confirmation{Card: t2.Card, CardHash: t2.Hash, Opened: opened, Accepted: accepted, Why: why}
	}
	t4 := entry(w.queue(asOlivia, "olivia"), "t4")
	for _, c := range []struct {
		name string
		yes  Confirmation
		want string
	}{
		{"it accepts none", yes("", t2.TestFiles), "these fakes passed every gate, so publish a spec whose tests catch them, or accept each of them, by its patch's hash, and no other: stub (" + stub + "), special (" + special + ")"},
		{"it accepts one of two", yes(why, t2.TestFiles, stub), "accept each of them"},
		{"it accepts one that was caught", yes(why, t2.TestFiles, stub, special, sum(patchOf("constant"))), "and no other"},
		{"it gives no reason", yes(" \n", t2.TestFiles, stub, special), "say why"},
		{"its reason is too long", yes(strings.Repeat("é", maxWhy+1), t2.TestFiles, stub, special), "the reason is 1001 characters long, and a lock takes 1000"},
		{"its test files weren't opened", yes(why, nil, stub, special), "has fakes that got past its tests: open each of its test files"},
		{"the card has none to accept", Confirmation{Card: t4.Card, CardHash: t4.Hash, Accepted: []string{stub}, Why: why}, "has no fakes to accept"},
	} {
		if _, err := confirm(c.yes); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}

	got, err := confirm(yes(" "+why+"\n", t2.TestFiles, special, stub, special))
	if err != nil || len(got.Locks) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	l := w.waitFor(w.desk.Data, "locks", "task", "t2", 1)[0].Data
	both := []string{stub, special}
	slices.Sort(both)
	if !slices.Equal(strs(l, "accepted"), both) || l["why"] != why || l["by"] != "olivia" || l["cardHash"] != t2.Hash {
		t.Fatalf("lock %+v", l)
	}
	checkSchema(t, "locks", l)
	if e := entry(w.queue(asOlivia, "olivia"), "t2"); e.Task != "" {
		t.Fatalf("t2 still waits for a lock: %+v", e)
	}
	w.waitUntilNext(t, "t2")
}

// waitUntilNext takes tasks as alice until the desk hands her this one.
func (w *world) waitUntilNext(t *testing.T, task string) {
	t.Helper()
	var got []string
	for range 4 {
		l := w.next(alice)
		if l.Task == task {
			return
		}
		got = append(got, l.Task)
		if err := w.desk.Release(context.Background(), alice, l.Task, WhyOther, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("the desk handed out %v, never %s", got, task)
}

// Over MCP, the board and the queue tell anyone's agent what a locker of
// such a card can do, and the locker's own call does it.
func TestMCPAcceptsFakes(t *testing.T) {
	w, t2, want := passedBy(t)
	url := w.mcpURL()
	person, agent := connect(t, url, &caller.Claims{Sub: "olivia"}), connect(t, url, &bobsClaude)
	var st Status
	must(t, agent, ToolStatus, ProblemIn{Problem: "p1"}, &st)
	ts := taskIn(t, st, "t2")
	if reasons(ts) != NeedsSpec || !strings.Contains(ts.Attention[0].Fix, "Draft a new spec whose tests catch the fakes") ||
		!strings.Contains(ts.Attention[0].Fix, "can accept them and lock this one") {
		t.Fatalf("t2 needs %+v", ts.Attention)
	}
	var q Queue
	must(t, agent, ToolLocks, ProblemIn{Problem: "p1"}, &q)
	if got := entry(q, "t2").Acceptable; !slices.Equal(got, want) {
		t.Fatalf("bob's agent reads %+v, want %+v", got, want)
	}

	yes := Confirmation{Card: t2.Card, CardHash: t2.Hash, Opened: t2.TestFiles}
	refused(t, person, ToolConfirm, ConfirmIn{Problem: "p1", Cards: []Confirmation{yes}}, "accept each of them")
	for _, f := range want {
		yes.Accepted = append(yes.Accepted, f.Patch)
	}
	yes.Why = "a review sees both at once"
	var got Confirmed
	must(t, person, ToolConfirm, ConfirmIn{Problem: "p1", Cards: []Confirmation{yes}}, &got)
	if len(got.Locks) != 1 {
		t.Fatalf("confirmed %+v", got)
	}
}

// What else blocks a card can't be accepted, so neither can its fakes.
func TestConfirmAcceptsOnlyFakes(t *testing.T) {
	w := attackWorld(t)
	rec := w.fakes(bobsAssistant, "s-t2", "stub")
	c := covering(testCard("p1", "t2", specBody("p1", "t2"), false, problems.RiskLow), rec)
	c.Fakes = []problems.FakeCheck{{Name: "stub", Attack: rec.ID, Patch: sum(patchOf("stub"))}}
	c.Findings = append(c.Findings, problems.Finding{Kind: problems.FindFlaky, Blocks: true, Detail: "one run failed"})
	path, data := w.card(c, "s-t2", w.now())
	if _, ok := data["acceptable"]; ok {
		t.Fatalf("the card says a locker may accept %v", data["acceptable"])
	}
	t2 := entry(w.queue(asOlivia, "olivia"), "t2")
	if t2.Card != lastSegment(path) || t2.Blocking != 2 || t2.Acceptable != nil {
		t.Fatalf("t2 %+v", t2)
	}
	_, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: t2.Card, CardHash: t2.Hash,
		Opened: t2.TestFiles, Accepted: []string{sum(patchOf("stub"))}, Why: "it is far-fetched"}}, "")
	if err == nil || !strings.Contains(err.Error(), "blocks the lock: fake-passes") {
		t.Fatalf("a card with a flaky test: %v", err)
	}
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting for a card %q", got)
	}
}

// A card from before cards said what a locker may accept can't be locked on,
// so the checker writes one that does.
func TestOlderCardIsWrittenAnew(t *testing.T) {
	w := attackWorld(t)
	rec := w.fakes(bobsAssistant, "s-t2", "stub")
	c := covering(testCard("p1", "t2", specBody("p1", "t2"), false, problems.RiskLow), rec)
	c.Fakes = []problems.FakeCheck{{Name: "stub", Attack: rec.ID, Patch: sum(patchOf("stub"))}}
	c.Runs = 5 // another check than the new card's
	path, data, err := CardDoc(c, "s-t2", w.now())
	if err != nil {
		t.Fatal(err)
	}
	delete(data, "acceptable")
	w.write(checkerClaims, create(path, data))

	t2 := entry(w.queue(asOlivia, "olivia"), "t2")
	if t2.Card != lastSegment(path) || t2.State != CardBlocked || t2.Acceptable != nil {
		t.Fatalf("t2 with an older card %+v", t2)
	}
	if _, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: t2.Card, CardHash: t2.Hash,
		Opened: t2.TestFiles, Accepted: []string{sum(patchOf("stub"))}, Why: "it is far-fetched"}}, ""); err == nil || !strings.Contains(err.Error(), "blocks the lock") {
		t.Fatalf("confirming an older card: %v", err)
	}
	if got, want := w.waiting(), "s-t2:"+rec.ID; got != want {
		t.Fatalf("waiting for a card %q, want %q", got, want)
	}
	w.ran("s-t2", specBody("p1", "t2"), rec, "passes")
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting once the card is written anew: %q", got)
	}
	if t2 := entry(w.queue(asOlivia, "olivia"), "t2"); len(t2.Acceptable) != 1 {
		t.Fatalf("t2 with a new card %+v", t2)
	}
}

// Two lock assistants can write the same fake: the card's document names
// its patch once, and a yes to it covers both.
func TestAcceptOneFakeOfTwoAssistants(t *testing.T) {
	c := testCard("p1", "t2", specBody("p1", "t2"), false, problems.RiskLow)
	c.Fakes = []problems.FakeCheck{{Name: "stub", Attack: "a1", Patch: sum("same")}, {Name: "nothing", Attack: "a2", Patch: sum("same")}}
	_, data, err := CardDoc(c, "s-t2", newWorld(t).now())
	if err != nil {
		t.Fatal(err)
	}
	if got := strs(data, "acceptable"); !slices.Equal(got, []string{sum("same")}) {
		t.Fatalf("acceptable %v", got)
	}
	checkSchema(t, "cards", data)
	if _, err := cardOf(dataapi.Doc{Path: "cards/x", Data: data}); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string][]any{"another": {sum("other")}, "one more": {sum("same"), sum("other")}} {
		data["acceptable"] = bad
		if _, err := cardOf(dataapi.Doc{Path: "cards/x", Data: data}); !errors.Is(err, ErrBadCard) {
			t.Errorf("a card that lists %s: %v", name, err)
		}
	}
	// A card that nothing blocks has none.
	_, data, err = CardDoc(testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskLow), "s-t2", newWorld(t).now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := data["acceptable"]; ok {
		t.Fatalf("a card that can be locked lists %v", data["acceptable"])
	}
	data["acceptable"] = []any{sum("same")}
	if _, err := cardOf(dataapi.Doc{Path: "cards/x", Data: data}); !errors.Is(err, ErrBadCard) {
		t.Errorf("a card that can be locked, with a fake to accept: %v", err)
	}
}
