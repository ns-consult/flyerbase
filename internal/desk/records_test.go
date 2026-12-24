package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var asLena = caller.Claims{Sub: "lena"}

// attacked has each assistant attack spec, and the checker write a card
// that ran the attacks. It returns the card's id.
func (w *world) attacked(task, spec, body string, by ...Assistant) string {
	w.t.Helper()
	var ran []problems.AttackRecord
	for _, a := range by {
		rec, err := w.attack(a, spec, sampleAttack())
		if err != nil {
			w.t.Fatalf("%s attacks %s: %v", a.Agent, spec, err)
		}
		ran = append(ran, rec)
	}
	path, _ := w.card(covering(testCard("p1", task, body, true, problems.RiskLow), ran...), spec, w.now())
	return lastSegment(path)
}

// confirm has person lock the card's spec.
func (w *world) confirm(claims caller.Claims, card string) {
	w.t.Helper()
	ctx := context.Background()
	doc, err := w.desk.Data.Get(ctx, "cards/"+card)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.desk.Confirm(ctx, as(w.url, claims), claims.Sub, "p1", []Confirmation{{Card: card, CardHash: str(doc.Data, "hash")}}, ""); err != nil {
		w.t.Fatalf("%s locks %s: %v", claims.Sub, card, err)
	}
	w.waitFor(w.desk.Data, "locks", "spec", str(doc.Data, "spec"), 1)
}

// judged records a hand-in alice made on a spec version, and the
// checker's verdict on it, with what became of the hidden tests.
func (w *world) judged(id, task, specHash, outcome string, holdout map[string]any) {
	w.t.Helper()
	w.write(asAlice, create("handins/"+id, map[string]any{"problem": "p1", "task": task, "specHash": specHash,
		"author": "alice", "patch": pubRepo + "/pull/1", "createdAt": stamp(w.now())}))
	v := map[string]any{"problem": "p1", "task": task, "handin": id, "specHash": specHash, "author": "alice",
		"outcome": outcome, "createdAt": stamp(w.now())}
	if holdout != nil {
		v["holdout"] = holdout
	}
	checkSchema(w.t, "verdicts", v)
	w.write(checkerClaims, create("verdicts/"+id, v))
}

// recordWorld is attackWorld after some work. olivia locked t1 and t3,
// which nobody attacked, and s-t2, which bob's assistant attacked; lena,
// p1's other locker, locked s-t2b, a later version of it that alice's
// assistant attacked, and s-t4, which both did. Wrong hand-ins got through
// s-t1's tests, and twice through s-t2's. Both assistants attacked s-t5
// too, which nobody has locked. It returns s-t5's card.
func recordWorld(t *testing.T) (*world, string) {
	t.Helper()
	w := attackWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"members": []any{"alice", "bob", "lena"},
		"lockers": []any{"olivia", "lena"}, "houseAgents": []any{"house", "house2", "drafter"}}))
	b1, b2, b4, b5 := specBody("p1", "t1"), specBody("p1", "t2"), specBody("p1", "t4"), specBody("p1", "t5")
	w.confirm(asOlivia, w.attacked("t2", "s-t2", b2, bobsAssistant))
	w.confirm(asLena, w.attacked("t4", "s-t4", b4, bobsAssistant, alicesAssistant))
	b2b := b2 + "# v2\n"
	w.spec("p1", "t2", "s-t2b", b2b)
	w.confirm(asLena, w.attacked("t2", "s-t2b", b2b, alicesAssistant))
	open := w.attacked("t5", "s-t5", b5, alicesAssistant, bobsAssistant)

	escaped := map[string]any{"ran": true, "passed": false}
	w.judged("h1", "t1", sum(b1), "fail", escaped)
	w.judged("h2", "t2", sum(b2), "fail", escaped)
	w.judged("h2again", "t2", sum(b2), "fail", escaped)
	// None of these is a wrong hand-in that got through a locked spec's
	// tests: they failed one, passed the hidden ones too, or had none to
	// run, and s-t5 isn't locked.
	w.judged("h2b", "t2", sum(b2b), "fail", map[string]any{"ran": false})
	w.judged("h2bspent", "t2", sum(b2b), "pass", map[string]any{"ran": false, "spent": true})
	w.judged("h4", "t4", sum(b4), "pass", map[string]any{"ran": true, "passed": true})
	w.judged("h4none", "t4", sum(b4), "fail", nil)
	w.judged("h5", "t5", sum(b5), "fail", escaped)
	return w, open
}

// A locked spec that let a wrong hand-in through counts once against each
// assistant that attacked it, and against the person who locked it. Only
// the version the hand-in was made on counts.
func TestRecords(t *testing.T) {
	w, open := recordWorld(t)
	ctx := context.Background()
	for person, want := range map[string]*Record{"olivia": {Specs: 3, Escaped: 2}, "lena": {Specs: 2}, "bob": nil} {
		if got := w.queue(caller.Claims{Sub: person}, person).YourLocks; (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("%s's locks: %+v, want %+v", person, got, want)
		}
	}

	// The card on s-t5 names alice's assistant first, and so does its list.
	want := []AssistantRecord{{Agent: alicesAssistant.Agent, Model: alicesAssistant.Model, Record: Record{Specs: 2}},
		{Agent: bobsAssistant.Agent, Model: bobsAssistant.Model, Record: Record{Specs: 2, Escaped: 1}}}
	v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", open)
	if err != nil || !slices.Equal(v.Records, want) {
		t.Fatalf("records on s-t5's card: %+v, %v; want %+v", v.Records, err, want)
	}

	// An assistant new to the problem has a record too, of nothing yet.
	first := w.attacked("t7", "s-t7", specBody("p1", "t7"), Assistant{Agent: "house2", Model: "extractor-r1"})
	v, err = w.desk.Card(ctx, as(w.url, asOlivia), "olivia", first)
	if got, _ := json.Marshal(v.Records); err != nil || string(got) != `[{"agent":"house2","model":"extractor-r1","specs":0,"escaped":0}]` {
		t.Fatalf("a new assistant's record: %s, %v", got, err)
	}
}

// Assistants' records show to the problem's owner and lockers, who decide
// on their cards, and a locker's to the locker alone. Neither names a
// spec, a hand-in or its author.
func TestRecordsShowTo(t *testing.T) {
	w, open := recordWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"lena"}}))
	for _, c := range []struct {
		who    string
		claims caller.Claims
		person string
		shows  bool
	}{
		{"the owner, who is no locker now", asOlivia, "olivia", true},
		{"a locker", asLena, "lena", true},
		{"a member", asBob, "bob", false},
		{"a house agent", house, "", false},
	} {
		v, err := w.desk.Card(ctx, as(w.url, c.claims), c.person, open)
		if err != nil || (len(v.Records) == 2) != c.shows || (v.Records == nil) == c.shows {
			t.Errorf("%s: %+v, %v", c.who, v.Records, err)
		}
	}

	// A visitor reads a public problem's queue and card, with no records.
	w.write(olivia, update("problems/p1", map[string]any{"visibility": "public"}))
	v, err := w.desk.Card(ctx, Client{URL: w.url}, "", open)
	if err != nil || v.Records != nil {
		t.Fatalf("a visitor: %+v, %v", v.Records, err)
	}
	if q, err := w.desk.Locks(ctx, Client{URL: w.url}, "", "p1"); err != nil || q.YourLocks != nil {
		t.Fatalf("a visitor's locks: %+v, %v", q.YourLocks, err)
	}

	// The tools say the same: a person's session gets their own record, and
	// so does their agent's.
	url := w.mcpURL()
	lenasClaude := caller.Claims{Sub: "client:cli:lena", Kind: "agent", AgentRev: "claude-sonnet-5", ActOnBehalf: "lena", Scope: "desk", Hops: 1}
	for who, c := range map[string]caller.Claims{"lena": asLena, "lena's agent": lenasClaude, "bob": asBob} {
		cs, shows := connect(t, url, &c), who != "bob"
		var q Queue
		must(t, cs, ToolLocks, ProblemIn{Problem: "p1"}, &q)
		var v CardView
		must(t, cs, ToolCard, CardIn{Card: open}, &v)
		if (q.YourLocks != nil && *q.YourLocks == Record{Specs: 2}) != shows || (len(v.Records) == 2) != shows {
			t.Errorf("%s over MCP: %+v, %+v", who, q.YourLocks, v.Records)
		}
	}

	// What shows is numbers beside the names the card has already.
	v, err = w.desk.Card(ctx, as(w.url, asLena), "lena", open)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(v.Records)
	if want := `[{"agent":"cc","model":"gpt-5.1","specs":2,"escaped":0},{"agent":"` + bobsClaude.Sub + `","model":"claude-opus-5-5","specs":2,"escaped":1}]`; string(got) != want {
		t.Fatalf("records as JSON %s, want %s", got, want)
	}
	q, _ := json.Marshal(w.queue(asLena, "lena"))
	if !strings.HasSuffix(string(q), `,"yourLocks":{"specs":2,"escaped":0}}`) {
		t.Fatalf("queue as JSON %s", q)
	}
}

func TestDecides(t *testing.T) {
	p := problem{owner: "olivia", members: []string{"bob"}, lockers: []string{"lena", ""}, houseAgents: []string{"house"}}
	for person, want := range map[string]bool{"olivia": true, "lena": true, "bob": false, "house": false, "": false} {
		if p.decides(person) != want {
			t.Errorf("%q decides: %v, want %v", person, !want, want)
		}
	}
	if (problem{}).decides("") {
		t.Error("nobody decides on a problem with no owner")
	}
}

// A record the desk can't work out is an error, not a clean one.
func TestRecordsWithTheDataAPIDown(t *testing.T) {
	w, open := recordWorld(t)
	ctx := context.Background()
	noVerdicts := w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
		return r.URL.Path == "/v1/query" && strings.Contains(string(body), `"verdicts"`)
	}})
	if _, err := noVerdicts.Locks(ctx, as(w.url, asOlivia), "olivia", "p1"); status(err) != http.StatusServiceUnavailable {
		t.Errorf("olivia's queue: %v", err)
	}
	if _, err := noVerdicts.Card(ctx, as(w.url, asOlivia), "olivia", open); status(err) != http.StatusServiceUnavailable {
		t.Errorf("the card for olivia: %v", err)
	}
	// Whoever gets no record needs no verdicts.
	if _, err := noVerdicts.Locks(ctx, as(w.url, asBob), "bob", "p1"); err != nil {
		t.Errorf("bob's queue: %v", err)
	}
	if _, err := noVerdicts.Card(ctx, as(w.url, asBob), "bob", open); err != nil {
		t.Errorf("the card for bob: %v", err)
	}
	noProblem := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return r.URL.Path == "/v1/documents/problems/p1" }})
	if _, err := noProblem.Card(ctx, as(w.url, asOlivia), "olivia", open); status(err) != http.StatusServiceUnavailable {
		t.Errorf("the card with no problem to read: %v", err)
	}
}
