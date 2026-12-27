package desk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var (
	asOlivia = caller.Claims{Sub: "olivia"}
	asAlice  = caller.Claims{Sub: "alice"}
	asBob    = caller.Claims{Sub: "bob"}
)

// queueWorld is newWorld with three more open tasks on p1: t4 and t5 have
// house agents' specs with cards, ready and read-first, t6 has alice's
// spec with a card that found a passing fake, and t2 has a spec with no
// card yet. olivia is p1's only locker.
func queueWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	var tasks []dataapi.BatchWrite
	for i, id := range []string{"t4", "t5", "t6"} {
		tasks = append(tasks, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Task " + id,
			"contentHash": sum(id), "status": "open", "createdAt": stamp(w.clock.Add(time.Duration(10+i) * time.Minute))}))
	}
	w.write(olivia, tasks...)
	w.spec("p1", "t4", "s-t4", specBody("p1", "t4"))
	w.spec("p1", "t5", "s-t5", specBody("p1", "t5"))
	w.write(asAlice, create("specs/s-t6", map[string]any{"problem": "p1", "task": "t6", "hash": sum(specBody("p1", "t6")),
		"writer": "alice", "body": specBody("p1", "t6"), "files": map[string]any{"tests/double_test.go": lockedTest}}))
	w.card(testCard("p1", "t4", specBody("p1", "t4"), true, problems.RiskLow), "s-t4", w.clock.Add(time.Minute))
	w.card(testCard("p1", "t5", specBody("p1", "t5"), true, problems.RiskHigh), "s-t5", w.clock.Add(2*time.Minute))
	w.card(testCard("p1", "t6", specBody("p1", "t6"), false, problems.RiskLow), "s-t6", w.clock.Add(3*time.Minute))
	return w
}

func (w *world) queue(c caller.Claims, person string) Queue {
	w.t.Helper()
	q, err := w.desk.Locks(context.Background(), as(w.url, c), person, "p1")
	if err != nil {
		w.t.Fatalf("queue for %s: %v", c.Sub, err)
	}
	return q
}

func entry(q Queue, task string) QueueCard {
	for _, c := range q.Cards {
		if c.Task == task {
			return c
		}
	}
	return QueueCard{}
}

func TestLockQueue(t *testing.T) {
	w := queueWorld(t)
	q := w.queue(asOlivia, "olivia")
	var order []string
	for _, c := range q.Cards {
		order = append(order, c.Task+":"+c.State)
	}
	// Locked t1 and t3 are on the desk, not in the queue.
	if strings.Join(order, " ") != "t4:ready t5:read-first t6:blocked t2:unchecked" {
		t.Fatalf("queue %v", order)
	}
	t4 := entry(q, "t4")
	if t4.Card == "" || len(t4.Hash) != 64 || t4.Agent != "drafter" || t4.Writer != "" || t4.TaskTitle != "Task t4" || t4.Risk != "low" ||
		len(t4.TestFiles) != 1 || t4.TestFiles[0] != "calc/double_test.go@"+sum(lockedTest) || !strings.Contains(t4.Summary, "t4 (problem p1): lockable, low risk") {
		t.Fatalf("t4 %+v", t4)
	}
	if t5 := entry(q, "t5"); t5.Risk != "high" || len(t5.Areas) != 1 || t5.Areas[0] != "auth" {
		t.Fatalf("t5 %+v", t5)
	}
	if t6 := entry(q, "t6"); t6.Blocking != 1 || t6.Writer != "alice" || t6.Yours {
		t.Fatalf("t6 for olivia %+v", t6)
	}
	if t6 := entry(w.queue(asAlice, "alice"), "t6"); !t6.Yours {
		t.Fatalf("alice's own spec %+v", t6)
	}

	// A new version of t6's spec waits for its own card; the old card is
	// out of date. The checker writing again supersedes the older card.
	old := entry(q, "t6").Card
	body := specBody("p1", "t6") + "# v2\n"
	w.write(asAlice, create("specs/s-t6b", map[string]any{"problem": "p1", "task": "t6", "hash": sum(body), "writer": "alice",
		"body": body, "files": map[string]any{"tests/double_test.go": lockedTest}, "createdAt": stamp(w.clock.Add(time.Hour))}))
	if e := entry(w.queue(asOlivia, "olivia"), "t6"); e.State != CardUnchecked || e.Spec != "s-t6b" || e.Card != "" {
		t.Fatalf("t6 after a new spec %+v", e)
	}
	if v, err := w.desk.Card(context.Background(), as(w.url, asBob), "bob", old); err != nil || v.State != CardSuperseded {
		t.Fatalf("old card: %+v, %v", v.QueueCard, err)
	}
	p1, d1 := w.card(testCard("p1", "t6", body, true, problems.RiskHigh), "s-t6b", w.clock.Add(61*time.Minute))
	p2, _ := w.card(testCard("p1", "t6", body, true, problems.RiskLow), "s-t6b", w.clock.Add(62*time.Minute))
	if e := entry(w.queue(asOlivia, "olivia"), "t6"); e.Card != lastSegment(p2) || e.State != CardReady {
		t.Fatalf("t6 with two cards %+v", e)
	}
	v, err := w.desk.Card(context.Background(), as(w.url, asBob), "bob", lastSegment(p1))
	if err != nil || v.State != CardSuperseded {
		t.Fatalf("first card on s-t6b: %+v, %v", v.QueueCard, err)
	}
	// A person confirms only the card the queue shows now: not one on an
	// older spec, nor an older card on the newest spec.
	for _, c := range []Confirmation{{Card: old, CardHash: entry(q, "t6").Hash},
		{Card: lastSegment(p1), CardHash: d1["hash"].(string), Opened: v.TestFiles}} {
		if _, err := w.desk.Confirm(context.Background(), as(w.url, asOlivia), "olivia", "p1", []Confirmation{c}, ""); err == nil ||
			!strings.Contains(err.Error(), "out of date") {
			t.Fatalf("confirming card %s: %v", c.Card, err)
		}
	}

	// Whoever reads the problem reads its queue: a visitor reads a public
	// problem's, and not a members-only one's.
	if _, err := w.desk.Locks(context.Background(), Client{URL: w.url}, "", "p1"); status(err) != 403 {
		t.Fatalf("a visitor read p1's queue: %v", err)
	}
	if q, err := w.desk.Locks(context.Background(), Client{URL: w.url}, "", "pub"); err != nil || len(q.Cards) != 0 {
		t.Fatalf("pub's queue: %+v, %v", q, err)
	}
}

func TestCardView(t *testing.T) {
	w := queueWorld(t)
	q := w.queue(asOlivia, "olivia")
	v, err := w.desk.Card(context.Background(), as(w.url, asBob), "bob", entry(q, "t5").Card)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != CardReadFirst || v.Body.Risk.Level != "high" || len(v.Files) != 1 {
		t.Fatalf("view %+v", v)
	}
	f := v.Files[0]
	if f.Path != "calc/double_test.go" || f.Source != "tests/double_test.go" || f.Content != lockedTest || f.Opened != "calc/double_test.go@"+sum(lockedTest) {
		t.Fatalf("file %+v", f)
	}
	if _, err := w.desk.Card(context.Background(), as(w.url, caller.Claims{Sub: "eve"}), "eve", v.Card); status(err) != 403 {
		t.Fatalf("an outsider read a card: %v", err)
	}
}

func TestConfirm(t *testing.T) {
	w := queueWorld(t)
	ctx := context.Background()
	q := w.queue(asOlivia, "olivia")
	t4, t5, t6 := entry(q, "t4"), entry(q, "t5"), entry(q, "t6")
	confirm := func(c caller.Claims, person string, cs ...Confirmation) (Confirmed, error) {
		return w.desk.Confirm(ctx, as(w.url, c), person, "p1", cs, "looks right")
	}
	yes := func(e QueueCard, opened ...string) Confirmation {
		return Confirmation{Card: e.Card, CardHash: e.Hash, Opened: opened}
	}
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want a refusal saying %q", err, want)
		}
	}

	// Nothing is written unless every card in the batch can be locked.
	_, err := confirm(asOlivia, "olivia", yes(t4), yes(t5))
	refused(err, "open each of its test files")
	_, err = confirm(asOlivia, "olivia", yes(t4), yes(t6))
	refused(err, "blocks the lock: fake-passes")
	_, err = confirm(asOlivia, "olivia", yes(t4), Confirmation{Card: t4.Card, CardHash: t5.Hash})
	if err != nil {
		t.Fatalf("a card repeated in a batch: %v", err) // the first yes counts
	}
	w.waitFor(w.desk.Data, "locks", "task", "t4", 1)
	got, err := confirm(asOlivia, "olivia", yes(t4))
	if err != nil || len(got.Locks) != 0 || len(got.Already) != 1 {
		t.Fatalf("confirming again: %+v, %v", got, err)
	}

	// One person's lock is enough: a second locker isn't asked for another.
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "problems/p1",
		Data: map[string]any{"lockers": []any{"olivia", "lena"}}, UpdateMask: []string{"lockers"}})
	_, err = confirm(caller.Claims{Sub: "lena"}, "lena", yes(t4))
	refused(err, "already locked")

	// A card is confirmed under its own problem.
	pub := w.waitFor(w.desk.Data, "cards", "problem", "pub", 1)[0]
	_, err = confirm(asOlivia, "olivia", Confirmation{Card: lastSegment(pub.Path), CardHash: str(pub.Data, "hash")})
	refused(err, "is for problem pub")

	// The rules decide who locks: not a member who isn't a locker, not an
	// agent, not the spec's writer.
	_, err = confirm(asBob, "bob", yes(t5, t5.TestFiles...))
	refused(err, "only problem p1's lockers lock its specs")
	if !errors.Is(err, ErrNotAllowed) || status(err) != 403 {
		t.Fatalf("bob locked: %v", err)
	}
	_, err = w.desk.Confirm(ctx, as(w.url, house), "", "p1", []Confirmation{yes(t5, t5.TestFiles...)}, "")
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("an agent locked: %v", err)
	}

	// A high-risk card is locked once its test files are opened, with the
	// hash the locker read.
	_, err = confirm(asOlivia, "olivia", Confirmation{Card: t5.Card, CardHash: t4.Hash, Opened: t5.TestFiles})
	refused(err, "read the card again")
	got, err = confirm(asOlivia, "olivia", yes(t5, t5.TestFiles...))
	if err != nil || len(got.Locks) != 1 {
		t.Fatalf("t5: %+v, %v", got, err)
	}
	docs := w.waitFor(w.desk.Data, "locks", "task", "t5", 1)
	l := docs[0].Data
	if l["by"] != "olivia" || l["card"] != t5.Card || l["cardHash"] != t5.Hash || l["note"] != "looks right" || len(strs(l, "opened")) != 1 {
		t.Fatalf("lock %+v", l)
	}
	checkSchema(t, "locks", l)

	// Locked tasks leave the queue and go on the desk.
	q = w.queue(asOlivia, "olivia")
	if entry(q, "t4").Task != "" || entry(q, "t5").Task != "" {
		t.Fatalf("queue after locks %+v", q.Cards)
	}
	if _, err := confirm(asOlivia, "olivia", yes(t5, t5.TestFiles...)); err != nil {
		t.Fatalf("again after the lock: %v", err)
	}
	for range 4 {
		l := w.next(alice)

		if l.Task == "t4" || l.Task == "t5" {
			return
		}
		if _, err := w.desk.Release(ctx, alice, l.Task, WhyOther, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("the desk never handed out t4 or t5")
}

// A locker needn't be one of the problem's members. They read the queue,
// its cards and the feed, and lock a spec, and the desk gives them no task.
func TestLockerWhoIsNoMember(t *testing.T) {
	w := queueWorld(t)
	ctx := context.Background()
	lena := caller.Claims{Sub: "lena"}
	if _, err := w.desk.Locks(ctx, as(w.url, lena), "lena", "p1"); status(err) != 403 {
		t.Fatalf("lena read the queue before olivia named her: %v", err)
	}
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"olivia", "lena"}}))
	t5 := entry(w.queue(lena, "lena"), "t5")
	v, err := w.desk.Card(ctx, as(w.url, lena), "lena", t5.Card)
	if err != nil || v.State != CardReadFirst || len(v.Files) != 1 {
		t.Fatalf("lena reads t5's card: %+v, %v", v, err)
	}
	got, err := w.desk.Confirm(ctx, as(w.url, lena), "lena", "p1", []Confirmation{{Card: t5.Card, CardHash: t5.Hash, Opened: t5.TestFiles}}, "")
	if err != nil || len(got.Locks) != 1 {
		t.Fatalf("lena locks t5: %+v, %v", got, err)
	}
	st := w.feed(&lena, Caller{Person: "lena"}, "p1", func(st Status) bool { return states(st) != "" })
	if len(st.Tasks) != 6 {
		t.Fatalf("lena's feed %+v", st.Tasks)
	}
	cs := connect(t, w.mcpURL(), &lena)
	var ps ProblemsOut
	must(t, cs, ToolProblems, map[string]any{}, &ps)
	if !slices.ContainsFunc(ps.Problems, func(p ProblemInfo) bool { return p.ID == "p1" && !p.Works }) {
		t.Fatalf("lena's problems %+v", ps.Problems)
	}
	refused(t, cs, ToolNext, ProblemIn{Problem: "p1"}, "lena doesn't work on problem p1")
}

// A card whose body isn't what its hash or fields say is refused.
func TestBadCard(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	path, data, err := CardDoc(testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskLow), "s-t2", w.clock)
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "cards", data)
	data["lockable"] = true
	data["risk"] = problems.RiskLow
	data["body"] = strings.Replace(data["body"].(string), `"runs":3`, `"runs":4`, 1)
	w.write(checkerClaims, create(path, data))
	if _, err := w.desk.Card(ctx, as(w.url, asBob), "bob", lastSegment(path)); !errors.Is(err, ErrBadCard) {
		t.Fatalf("a card that doesn't match its hash: %v", err)
	}
	if _, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: lastSegment(path), CardHash: data["hash"].(string)}}, ""); !errors.Is(err, ErrBadCard) {
		t.Fatalf("confirming it: %v", err)
	}
	if e := entry(w.queue(asOlivia, "olivia"), "t2"); e.State != CardUnchecked {
		t.Fatalf("t2 with only a bad card %+v", e)
	}
}

// A card whose fields don't say what its body says is refused, though its
// hash matches: the rules go by the fields, and the person by the body.
func TestCardFieldsMatchBody(t *testing.T) {
	w := newWorld(t)
	for _, tc := range []struct {
		name     string
		lockable bool
		risk     string
		tamper   func(map[string]any)
	}{
		{"lockable", false, problems.RiskLow, func(d map[string]any) { d["lockable"] = true }},
		{"risk", true, problems.RiskHigh, func(d map[string]any) { d["risk"] = problems.RiskLow }},
		{"test files", true, problems.RiskLow, func(d map[string]any) { d["testFiles"] = []any{"calc/other_test.go@" + sum("x")} }},
	} {
		path, data, err := CardDoc(testCard("p1", "t2", specBody("p1", "t2"), tc.lockable, tc.risk), "s-t2", w.clock)
		if err != nil {
			t.Fatal(err)
		}
		tc.tamper(data)
		w.write(checkerClaims, create(path, data))
		if _, err := w.desk.Card(context.Background(), as(w.url, asBob), "bob", lastSegment(path)); !errors.Is(err, ErrBadCard) || !strings.Contains(err.Error(), "fields") {
			t.Fatalf("a card whose %s field disagrees with its body: %v", tc.name, err)
		}
	}
}

// The log says which card is newest, not the createdAt its writer put on it.
func TestNewestCardByLog(t *testing.T) {
	w := newWorld(t)
	body := specBody("p1", "t2")
	w.card(testCard("p1", "t2", body, true, problems.RiskHigh), "s-t2", w.clock.Add(100*time.Minute))
	second, _ := w.card(testCard("p1", "t2", body, true, problems.RiskLow), "s-t2", w.clock.Add(50*time.Minute))
	if e := entry(w.queue(asOlivia, "olivia"), "t2"); e.Card != lastSegment(second) || e.State != CardReady {
		t.Fatalf("t2 after two cards %+v", e)
	}
}

// A lock an earlier try wrote, which the projection doesn't show yet, is
// reported as already there, and the rest of the batch is written.
func TestConfirmAfterLag(t *testing.T) {
	w := queueWorld(t)
	ctx := context.Background()
	q := w.queue(asOlivia, "olivia")
	t4, t5 := entry(q, "t4"), entry(q, "t5")
	if _, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: t4.Card, CardHash: t4.Hash}}, ""); err != nil {
		t.Fatal(err)
	}
	docs := w.waitFor(w.desk.Data, "locks", "task", "t4", 1)
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{}, queries: map[string][]byte{}, hidden: map[string]bool{docs[0].Path: true},
		api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	w.desk.Data = as(srv.URL, deskClaims)
	got, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", []Confirmation{
		{Card: t4.Card, CardHash: t4.Hash}, {Card: t5.Card, CardHash: t5.Hash, Opened: t5.TestFiles}}, "")
	if err != nil || len(got.Already) != 1 || got.Already[0] != t4.Card || len(got.Locks) != 1 || !strings.Contains(got.Locks[0], t5.Card) {
		t.Fatalf("confirm while the projection lags: %+v, %v", got, err)
	}
	if lag.served != 1 {
		t.Fatalf("hid the lock %d times, want 1", lag.served)
	}
}

// checkSchema validates a document against its contract's schema.
func checkSchema(t *testing.T, collection string, data map[string]any) {
	t.Helper()
	b, err := os.ReadFile("../../examples/problems/contracts/schemas/" + collection + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(data)
	var inst any
	_ = json.Unmarshal(raw, &inst)
	if err := r.Validate(inst); err != nil {
		t.Fatalf("%s document %s: %v", collection, raw, err)
	}
}

// waiting lists the specs that wait for the checker's card, as
// spec:attack,attack.
func (w *world) waiting() string {
	w.t.Helper()
	ws, err := (&Desk{Data: as(w.url, checkerClaims)}).WaitingForCards(context.Background(), "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, cw := range ws {
		var ids []string
		for _, a := range cw.Attacks {
			if a.Spec != lastSegment(cw.Spec.Path) || a.Hash == "" || a.Body == "" {
				w.t.Fatalf("attack %+v on %s", a, cw.Spec.Path)
			}
			ids = append(ids, a.ID)
		}
		out = append(out, lastSegment(cw.Spec.Path)+":"+strings.Join(ids, ","))
	}
	return strings.Join(out, " ")
}

// covering is testCard run with the attacks.
func covering(c problems.Card, attacks ...problems.AttackRecord) problems.Card {
	for _, a := range attacks {
		c.Assistants = append(c.Assistants, problems.AssistantCheck{Attack: a.ID, Hash: a.Hash, Agent: a.Assistant, Model: a.Model})
	}
	return c
}

// A card gives the fakes that got past the spec's must-pass tests, in full,
// from the attacks they came from: those that passed every gate and those
// that only other tests caught. The ones the tests caught stay out, as do
// those that say nothing about the tests, the writer's own, and any that
// isn't the one the checker ran.
func TestCardFakePatches(t *testing.T) {
	w := attackWorld(t)
	ctx := context.Background()
	patch := func(name string) string {
		return "diff --git a/calc/calc.go b/calc/calc.go\n+" + strings.TrimSuffix(name, "-twin") + "\n"
	}
	attack := func(a Assistant, names ...string) problems.AttackRecord {
		t.Helper()
		atk := problems.Attack{}
		for _, n := range names {
			atk.Fakes = append(atk.Fakes, problems.AttackFake{Name: n, Kind: problems.FakeSpecialCase, Wrong: "It knows " + n + ".", Patch: patch(a.Agent + n)})
		}
		rec, err := w.attack(a, "s-t2", atk)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	bobs, alices := attack(bobsAssistant, "passes", "passes-twin", "caught", "other-tests", "unbuilt"), attack(alicesAssistant, "passes")
	check := func(rec problems.AttackRecord, name, gate string, caught, untested bool) problems.FakeCheck {
		return problems.FakeCheck{Name: name, Attack: rec.ID, Patch: sum(patch(rec.Assistant + name)), Caught: caught, Untested: untested, Gate: gate}
	}
	c := testCard("p1", "t2", specBody("p1", "t2"), false, problems.RiskLow)
	c.Fakes = []problems.FakeCheck{
		{Name: "writers", Patch: sum("writers")},
		check(bobs, "passes", "", false, false),
		check(bobs, "caught", problems.GateMustPass, true, false),
		check(bobs, "other-tests", problems.GateKeepPassing, true, false),
		check(bobs, "unbuilt", problems.GateMustPass, false, true),
		check(alices, "passes", "", false, false),
		{Name: "caught", Attack: bobs.ID, Patch: sum("another patch")},
	}
	earlier := strings.Repeat("e", 40)
	c.Fakes[5].Base = earlier // the branch has moved on since alice's attack
	path, _ := w.card(covering(c, bobs, alices), "s-t2", w.now())
	got := func(rec problems.AttackRecord, name, gate string) FakePatch {
		p := patch(rec.Assistant + name)
		return FakePatch{Name: name, Attack: rec.ID, Kind: problems.FakeSpecialCase, Wrong: "It knows " + name + ".", Gate: gate, Patch: p, SHA256: sum(p)}
	}
	want := []FakePatch{got(bobs, "passes", ""), got(bobs, "other-tests", problems.GateKeepPassing), got(alices, "passes", "")}
	want[2].Base = earlier
	through := func(answer int) (CardView, *tap, error) {
		seen := &tap{refuse: func(r *http.Request, _ []byte) bool { return answer != 0 && strings.Contains(r.URL.Path, "/attacks/") }, answer: answer}
		bob := as(w.url, asBob)
		bob.HTTP = &http.Client{Transport: seen}
		v, err := w.desk.Card(ctx, bob, "bob", lastSegment(path))
		return v, seen, err
	}
	v, seen, err := through(0)
	if err != nil || !slices.Equal(v.FakePatches, want) {
		t.Fatalf("%+v, %v; want %+v", v.FakePatches, err, want)
	}
	if n := strings.Count(strings.Join(seen.sent, "\n"), "/attacks/"); n != 2 {
		t.Errorf("read the attacks in %d requests, want one for each of the 2: %q", n, seen.sent)
	}
	// Whoever may not read an attack still reads the card.
	for _, answer := range []int{http.StatusForbidden, http.StatusNotFound} {
		if v, _, err := through(answer); err != nil || v.Card == "" || v.FakePatches != nil {
			t.Errorf("the attacks answer %d: %+v, %v", answer, v.FakePatches, err)
		}
	}
	if _, _, err := through(http.StatusServiceUnavailable); status(err) != http.StatusServiceUnavailable {
		t.Errorf("the attacks can't be read: %v", err)
	}

	w.write(deskClaims, create("attacks/s-t5-broken", map[string]any{"problem": "p1", "task": "t5", "spec": "s-t5",
		"specHash": sum(specBody("p1", "t5")), "assistant": "house2", "model": "gpt-5.1", "body": "{}", "hash": sum("something else")}))
	c = testCard("p1", "t5", specBody("p1", "t5"), false, problems.RiskLow)
	c.Fakes = []problems.FakeCheck{{Name: "stub", Attack: "s-t5-broken", Patch: sum("stub")}}
	path, _ = w.card(c, "s-t5", w.now())
	if _, err := w.desk.Card(ctx, as(w.url, asBob), "bob", lastSegment(path)); !errors.Is(err, problems.ErrAttack) {
		t.Errorf("an attack that doesn't match its hash: %v", err)
	}
}

// A spec waits for the checker's card once a lock assistant has attacked
// it, until its newest card runs every attack on it, each at its hash. A
// card that misses one is no card: the queue shows its spec as waiting,
// and confirm refuses it.
func TestWaitingForCards(t *testing.T) {
	w := attackWorld(t)
	ctx := context.Background()
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting before any attack: %q", got)
	}
	a2, err := w.attack(bobsAssistant, "s-t2", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	// s-t4 has a ready card from before its attack.
	old := entry(w.queue(asOlivia, "olivia"), "t4")
	a4, err := w.attack(alicesAssistant, "s-t4", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := w.waiting(), "s-t2:"+a2.ID+" s-t4:"+a4.ID; got != want {
		t.Fatalf("waiting %q, want %q", got, want)
	}
	q := w.queue(asOlivia, "olivia")
	if t4 := entry(q, "t4"); t4.State != CardUnchecked || t4.Card != "" || t4.Attacks != 1 || t4.Spec != "s-t4" || t4.SpecHash != sum(specBody("p1", "t4")) {
		t.Fatalf("t4 with a card that misses its attack %+v", t4)
	}
	if v, err := w.desk.Card(ctx, as(w.url, asBob), "bob", old.Card); err != nil || v.State != CardSuperseded {
		t.Fatalf("the card that misses an attack: %+v, %v", v.QueueCard, err)
	}
	confirm := func(c QueueCard) error {
		_, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "p1", []Confirmation{{Card: c.Card, CardHash: c.Hash}}, "")
		return err
	}
	if err := confirm(old); err == nil || !strings.Contains(err.Error(), "card "+old.Card+" misses an attack on spec s-t4: wait for the checker's card") {
		t.Fatalf("confirming a card that misses an attack: %v", err)
	}

	// A card that names the attack at another hash didn't run it.
	other := a4
	other.Hash = sum("another attack")
	w.card(covering(testCard("p1", "t4", specBody("p1", "t4"), true, problems.RiskLow), other), "s-t4", w.clock.Add(time.Hour))
	if got, want := w.waiting(), "s-t2:"+a2.ID+" s-t4:"+a4.ID; got != want {
		t.Fatalf("waiting with a card on another hash %q, want %q", got, want)
	}
	// The checker's card with the attack is the queue's again.
	p, _ := w.card(covering(testCard("p1", "t4", specBody("p1", "t4"), true, problems.RiskLow), a4), "s-t4", w.clock.Add(2*time.Hour))
	if got, want := w.waiting(), "s-t2:"+a2.ID; got != want {
		t.Fatalf("waiting once s-t4's card runs its attack %q, want %q", got, want)
	}
	t4 := entry(w.queue(asOlivia, "olivia"), "t4")
	if t4.State != CardReady || t4.Card != lastSegment(p) || t4.Attacks != 1 {
		t.Fatalf("t4 with a card that runs its attack %+v", t4)
	}
	if err := confirm(old); err == nil || !strings.Contains(err.Error(), "out of date") {
		t.Fatalf("confirming the older card: %v", err)
	}

	// A second attack waits for a card with both, which lists them by id.
	houseTwo := Assistant{Agent: "house2", Model: "extractor-r1"}
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "problems/p1", Data: map[string]any{"houseAgents": []any{"house", "house2", "drafter"}},
		UpdateMask: []string{"houseAgents"}})
	a4b, err := w.attack(houseTwo, "s-t4", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	both := []string{a4.ID, a4b.ID}
	slices.Sort(both)
	if got, want := w.waiting(), "s-t2:"+a2.ID+" s-t4:"+strings.Join(both, ","); got != want {
		t.Fatalf("waiting after a second attack %q, want %q", got, want)
	}
	if err := confirm(t4); err == nil || !strings.Contains(err.Error(), "misses an attack on spec s-t4") {
		t.Fatalf("confirming the card that ran the first attack only: %v", err)
	}
	w.card(covering(testCard("p1", "t4", specBody("p1", "t4"), true, problems.RiskLow), a4b, a4), "s-t4", w.clock.Add(3*time.Hour))
	if got, want := w.waiting(), "s-t2:"+a2.ID; got != want {
		t.Fatalf("waiting once s-t4's card runs both attacks %q, want %q", got, want)
	}

	// A newer spec, a locked one, and a closed task's wait for no card.
	body := specBody("p1", "t2") + "# v2\n"
	w.spec("p1", "t2", "s-t2b", body)
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting after t2's new spec: %q", got)
	}
	a2b, err := w.attack(bobsAssistant, "s-t2b", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := w.waiting(), "s-t2b:"+a2b.ID; got != want {
		t.Fatalf("waiting after the attack on t2's new spec %q, want %q", got, want)
	}
	w.lock("p1", "t2", "s-t2b", body, 0) // a locker locks it on a card that missed the attack
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting after s-t2b's lock: %q", got)
	}
	a7, err := w.attack(bobsAssistant, "s-t7", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := w.waiting(), "s-t7:"+a7.ID; got != want {
		t.Fatalf("waiting after the attack on s-t7 %q, want %q", got, want)
	}
	w.write(olivia, dataapi.BatchWrite{Op: "update", Path: "tasks/t7", Data: map[string]any{"status": "closed"}, UpdateMask: []string{"status"}})
	if got := w.waiting(); got != "" {
		t.Fatalf("waiting after t7 closed: %q", got)
	}
}

// Nothing waits on a problem that nobody has opened yet. A Data API at a wrong
// address doesn't have it either, and the checker hears of that.
func TestWaitingForCardsUnopened(t *testing.T) {
	w := attackWorld(t)
	for url, want := range map[string]string{w.url: "", w.url + "/nope": "404"} {
		waits, err := (&Desk{Data: as(url, checkerClaims)}).WaitingForCards(context.Background(), "unopened")
		if len(waits) != 0 || (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Fatalf("at %s: %v, %v", url, waits, err)
		}
	}
}

func TestAttacksWord(t *testing.T) {
	for n, want := range map[int]string{1: "an attack", 2: "2 attacks", 5: "5 attacks"} {
		if got := attacksWord(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
}
