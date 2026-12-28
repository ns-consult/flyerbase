package deskcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// queueTest is the test file the stand-in desk's high-risk spec locks. It
// carries an escape sequence, which card must not print as one.
const queueTest = "package calc\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tt.Log(\"\x1b[2J\")\n}\n"

var (
	queueTestSHA = func() string { s := sha256.Sum256([]byte(queueTest)); return hex.EncodeToString(s[:]) }()
	queueFile    = "calc/double_test.go@" + queueTestSHA
)

const (
	cardT4 = "s-t4-00000000000000a4"   // ready, low risk
	cardT5 = "s-t5-00000000000000a5"   // read first: high risk
	cardT6 = "s-t6-00000000000000a6"   // blocked
	cardT7 = "s-t7-00000000000000a7"   // ready, olivia's own spec
	cardT3 = "s-t3-00000000000000a3"   // out of date: not in the queue
	cardT8 = "s-t8-00000000000000a8"   // bob's own, for the card view
	cardPb = "s-pb-00000000000000b1"   // another problem's
	cardG1 = "s-g1-0000000000000001"   // blocked by two fakes alone
	cardG2 = "s-g2-0000000000000002"   // blocked by them and a flaky test
	cardG3 = "s-g3-0000000000000003"   // blocked by them alone, bob's own
	cardG4 = "s-g4-0000000000000004"   // ready
	cardA1 = "t1-7-a-0000000000000001" // tests against a change, which fails them
	cardA2 = "t1-7-b-0000000000000002" // some that it passes
	cardA3 = "t1-7-c-0000000000000003" // some that it fails, with a known gap
	cardA4 = "t1-7-d-0000000000000004" // some that it fails, and that nobody can lock
)

// stubQueue is the stand-in desk's lock queue of problem pilot.
func stubQueue() []desk.QueueCard {
	return []desk.QueueCard{
		{State: desk.CardReady, Card: cardT4, Hash: strings.Repeat("4", 64), Task: "t4", TaskTitle: "Add \x1b[31mdouble", Spec: "s-t4",
			Agent: "house", Risk: problems.RiskLow, TestFiles: []string{queueFile}},
		{State: desk.CardReadFirst, Card: cardT5, Hash: strings.Repeat("5", 64), Task: "t5", TaskTitle: "Sign-in", Spec: "s-t5",
			Writer: "alice", Risk: problems.RiskHigh, Areas: []string{"auth"}, TestFiles: []string{queueFile},
			Earlier: []desk.EarlierFake{{Name: "stub", Spec: "s-t5b", Now: desk.EarlierCaught}, {Name: "known\x1b[2J", Spec: "s-t5b", Now: desk.EarlierPasses},
				{Name: "old", Spec: "s-t5a", Now: desk.EarlierUntested}, {Name: "one", Spec: "s-t5a", Now: desk.EarlierCaught}, {Name: "zero", Spec: "s-t5a", Now: desk.EarlierPasses}}},
		{State: desk.CardBlocked, Card: cardT6, Hash: strings.Repeat("6", 64), Task: "t6", TaskTitle: "Halve", Spec: "s-t6",
			Writer: "bob", Risk: problems.RiskLow, Blocking: 1},
		{State: desk.CardReady, Card: cardT7, Hash: strings.Repeat("7", 64), Task: "t7", TaskTitle: "Triple", Spec: "s-t7",
			Writer: "olivia", Risk: problems.RiskLow, Earlier: []desk.EarlierFake{{Name: "stub", Spec: "s-t7a", Now: desk.EarlierCaught}}},
		{State: desk.CardUnchecked, Task: "t2", TaskTitle: "Square", Spec: "s-t2", Agent: "house", Attacks: 1},
		{State: desk.CardUnchecked, Task: "t9", TaskTitle: "Cube", Spec: "s-t9", Agent: "house"},
	}
}

// gaps are the fakes that got past the tests of problem gaps: two passed
// every gate, and one was caught by other tests.
var gaps = []desk.FakePatch{
	{Name: "stub", Attack: "s-g1-a1", Kind: problems.FakeStub, Patch: "diff one", SHA256: strings.Repeat("a", 64)},
	{Name: "known\x1b[2J", Attack: "s-g1-a2", Kind: problems.FakeSpecialCase, Patch: "diff two", SHA256: strings.Repeat("b", 64)},
	{Name: "late", Attack: "s-g1-a2", Kind: problems.FakeOther, Gate: problems.GateKeepPassing, Patch: "diff three", SHA256: strings.Repeat("c", 64)},
}

// gapQueue is the stand-in desk's lock queue of problem gaps.
func gapQueue() []desk.QueueCard {
	card := func(id, hash, task, state string, more ...desk.PassingFake) desk.QueueCard {
		return desk.QueueCard{State: state, Card: id, Hash: strings.Repeat(hash, 64), Task: task, TaskTitle: "Task " + task, Spec: "s-" + task,
			Agent: "house", Risk: problems.RiskLow, TestFiles: []string{queueFile}, Acceptable: more}
	}
	var both []desk.PassingFake
	for _, f := range gaps[:2] {
		both = append(both, desk.PassingFake{Name: f.Name, Attack: f.Attack, Patch: f.SHA256})
	}
	own := card(cardG3, "3", "g3", desk.CardBlocked, both...)
	own.Writer, own.Agent = "bob", ""
	return []desk.QueueCard{card(cardG4, "4", "g4", desk.CardReady), card(cardG1, "1", "g1", desk.CardBlocked, both...),
		card(cardG2, "2", "g2", desk.CardBlocked), own}
}

func (w *deskWorld) isConfirmed(card string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.confirmed[card]
}

// person is whom a caller of the stand-in desk is or acts for.
func person(who string) string {
	if rest, ok := strings.CutPrefix(who, "client:"); ok {
		return rest[strings.LastIndex(rest, ":")+1:]
	}
	return who
}

// stubFakes are the fakes that got past the blocked card's tests: two lock
// assistants named theirs alike.
var stubFakes = []desk.FakePatch{
	{Name: "stub", Attack: "s-t6-a1", Kind: problems.FakeStub, Patch: "diff --git a/half.go b/half.go\n+\x1b[2J one\n"},
	{Name: "stub", Attack: "s-t6-a2", Kind: problems.FakeSpecialCase, Gate: problems.GateKeepPassing, Patch: "diff --git a/half.go b/half.go\n+two"},
}

// view is the stand-in desk's view of a card, for the caller who.
func (w *deskWorld) view(id, who string) (desk.CardView, bool) {
	for _, c := range append(append(stubQueue(), gapQueue()...),
		desk.QueueCard{State: desk.CardSuperseded, Card: cardT3, Hash: strings.Repeat("3", 64), Task: "t3", Spec: "s-t3a", Risk: problems.RiskLow},
		desk.QueueCard{State: desk.CardReady, Card: cardPb, Hash: strings.Repeat("b", 64), Task: "t1", Spec: "s-pb", Risk: problems.RiskLow},
		desk.QueueCard{State: desk.CardReady, Card: cardT8, Hash: strings.Repeat("8", 64), Task: "t8", Spec: "s-t8", Writer: "bob", Risk: problems.RiskLow},
		desk.QueueCard{State: desk.CardAgainst, Card: cardA1, Hash: strings.Repeat("a", 64), Task: "t1", Spec: "t1-7-a", Risk: problems.RiskLow, Against: "t1-7\x1b[2J"},
		desk.QueueCard{State: desk.CardAgainst, Card: cardA2, Hash: strings.Repeat("a", 64), Task: "t1", Spec: "t1-7-b", Risk: problems.RiskLow},
		desk.QueueCard{State: desk.CardAgainst, Card: cardA3, Hash: strings.Repeat("a", 64), Task: "t1", Spec: "t1-7-c", Risk: problems.RiskLow,
			Acceptable: []desk.PassingFake{{Name: "stub", Attack: "s-t1-a1", Patch: strings.Repeat("f", 64)}}},
		desk.QueueCard{State: desk.CardAgainst, Card: cardA4, Hash: strings.Repeat("a", 64), Task: "t1", Spec: "t1-7-d", Risk: problems.RiskLow}) {
		if c.Card != id {
			continue
		}
		c.Yours = c.Writer != "" && c.Writer == person(who)
		if w.isConfirmed(c.Card) {
			c.State = desk.CardLocked
		}
		problem := "pilot"
		switch {
		case id == cardPb:
			problem = "pub"
		case strings.HasPrefix(id, "s-g"):
			problem = "gaps"
		}
		v := desk.CardView{QueueCard: c, Body: problems.Card{Task: c.Task, Problem: problem, Lockable: c.State != desk.CardBlocked,
			Risk: problems.Risk{Level: c.Risk, Areas: c.Areas}, Runs: 3,
			Tests: []problems.BaseTest{{Package: "calc", Test: "TestDouble", Results: []string{"fail", "fail", "fail"}}}}}
		for _, f := range c.TestFiles {
			v.Files = append(v.Files, desk.CardFile{Path: "calc/double_test.go", Source: "tests/double_test.go", SHA256: queueTestSHA,
				Opened: f, Content: queueTest})
		}
		if c.State == desk.CardAgainst {
			v.Body.Against = &problems.AgainstCheck{Handin: "t1-7\x1b[2J", Fails: id != cardA2}
			v.Body.Lockable = id == cardA1
			v.Objection = &desk.Reading{Agent: "client:antigravity:alice", Model: "gemini-3-pro", Seat: desk.SeatOwn, Objects: true, Says: "Wrong for\n-3\x1b[2J.", Test: &desk.Brought{Card: id}}
			switch id {
			case cardA1:
				v.Objection.Test.Opinion = &desk.Opinion{Agent: "client:claude-code:bob", Model: "claude-opus-5-6", Seat: desk.SeatOwn, Maker: true, Agrees: true, Says: "It says so\nin the \x1b[2Jitem."}
			case cardA3:
				v.Objection.Test.Opinion = &desk.Opinion{Agent: "house", Model: "gpt-5.1", Seat: desk.SeatHouse, Says: "Nobody asked for that."}
			case cardA4:
				v.Objection = nil // as a desk from before second opinions has it
			}
		}
		if id == cardT5 && person(who) == "bob" {
			v.Records = []desk.AssistantRecord{{Agent: "cc\x1b[2J", Model: "gpt-5.1", Record: desk.Record{Specs: 4, Escaped: 1}},
				{Agent: "house2", Record: desk.Record{Specs: 1}}, {Agent: "house3", Model: "extractor-r1"}}
		}
		switch {
		case id == cardT6:
			v.FakePatches = stubFakes
		case problem == "gaps" && id != cardG4:
			v.FakePatches = gaps
		}
		return v, true
	}
	return desk.CardView{}, false
}

// lockTools gives a stand-in desk server desk_locks and desk_card.
func (w *deskWorld) lockTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolLocks}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ProblemIn) (*mcp.CallToolResult, desk.Queue, error) {
		who := w.record(req, desk.ToolLocks, in)
		q := desk.Queue{Problem: in.Problem, Cards: []desk.QueueCard{}}
		if in.Problem == "done" {
			q.YourLocks = &desk.Record{Specs: 1}
		}
		if in.Problem == "gaps" {
			q.Cards = gapQueue()
			for i := range q.Cards {
				q.Cards[i].Yours = q.Cards[i].Writer != "" && q.Cards[i].Writer == person(who)
			}
		}
		if in.Problem != "pilot" {
			return nil, q, nil
		}
		if person(who) == "bob" {
			q.YourLocks = &desk.Record{Specs: 3, Escaped: 2}
		}
		for _, c := range stubQueue() {
			if w.isConfirmed(c.Card) {
				continue // locked: on the desk, not in the queue
			}
			c.Yours = c.Writer != "" && c.Writer == person(who)
			q.Cards = append(q.Cards, c)
		}
		return nil, q, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolDiff}, func(_ context.Context, req *mcp.CallToolRequest, in desk.DiffIn) (*mcp.CallToolResult, beta.Diff, error) {
		w.record(req, desk.ToolDiff, in)
		return nil, beta.Diff{Base: "abc", Diff: "+a\x1b[2Jb"}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolCard}, func(_ context.Context, req *mcp.CallToolRequest, in desk.CardIn) (*mcp.CallToolResult, desk.CardView, error) {
		who := w.record(req, desk.ToolCard, in)
		if v, ok := w.view(in.Card, who); ok {
			return nil, v, nil
		}
		return nil, desk.CardView{}, fmt.Errorf("no card %s", in.Card)
	})
}

// confirmTool gives a stand-in desk server desk_confirm. A note "stale"
// gets the desk's refusal.
func (w *deskWorld) confirmTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolConfirm}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ConfirmIn) (*mcp.CallToolResult, desk.Confirmed, error) {
		who := w.record(req, desk.ToolConfirm, in)
		if in.Note == "stale" {
			return nil, desk.Confirmed{}, fmt.Errorf("card %s is out of date: read the queue again", in.Cards[0].Card)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.confirmed == nil {
			w.confirmed = map[string]bool{}
		}
		out := desk.Confirmed{Locks: []string{}}
		for _, c := range in.Cards {
			if w.confirmed[c.Card] {
				out.Already = append(out.Already, c.Card)
				continue
			}
			w.confirmed[c.Card] = true
			out.Locks = append(out.Locks, "locks/"+c.Card+"-"+who)
			if c.Card == cardA1 {
				out.TurnedDown = append(out.TurnedDown, desk.TurnedDown{Handin: "t1-7\x1b[2J", Task: "t1", Patch: "https://github.com/o/r/pull/7\x1b[2J"})
			}
		}
		return nil, out, nil
	})
}

func (w *deskWorld) callsTo(tool string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c.tool == tool {
			n++
		}
	}
	return n
}

func TestDeskLockQueue(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	agent := w.saved().Agent

	out := w.must("locks", "-problem", "pilot")
	if c := w.lastCall(); c.tool != desk.ToolLocks || c.who != agent || c.in.(desk.ProblemIn).Problem != "pilot" {
		t.Fatalf("call %+v", c)
	}
	for _, re := range []string{
		`(?m)^Lock queue of problem pilot: 2 ready, 1 to read first, 1 blocked, 1 waiting for a lock assistant, 1 waiting for the checker\.$`,
		`checker\.\nYou have locked 3 of its specs, and 2 let a wrong hand-in through\.\n\nSTATE `,
		`(?m)^A lock assistant attacks each new spec before the checker writes its card: an agent takes one with flyerbase desk review -problem pilot$`,
		`(?m)^STATE +TASK +RISK +CARD +BY +TITLE$`,
		`(?m)^ready +t4 +low +` + cardT4 + ` +house +Add \x{FFFD}\[31mdouble$`,
		`(?m)^read-first +t5 +high +` + cardT5 + ` +alice +Sign-in$`,
		`(?m)^blocked +t6 +low +` + cardT6 + ` +you +Halve$`,
		`(?m)^ready +t7 +low +` + cardT7 + ` +olivia +Triple$`,
		`(?m)^unchecked +t2 +- +- +house +Square$`,
		`Cube\n\nFakes that got past earlier versions of a spec, on its newest:\n  t5: 2 caught, 2 not caught \(known\x{FFFD}\[2J, zero\), 1 untested \(old\)\n  t7: 1 caught\n\nLock the ready ones`,
		`flyerbase desk confirm -problem pilot -ready`,
		`flyerbase desk card -card CARD`,
		`needs a new version`,
	} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Fatalf("queue doesn't match %s:\n%s", re, out)
		}
	}

	for now, want := range map[string]string{desk.EarlierCaught: "1 caught", desk.EarlierPasses: "1 not caught (stub)", desk.EarlierUntested: "1 untested (stub)"} {
		if got := earlierSays([]desk.EarlierFake{{Name: "stub", Now: now}}); got != want {
			t.Errorf("an earlier fake that is %s: %q, want %q", now, got, want)
		}
	}
	var first strings.Builder
	if err := (&deskCLI{stdout: &first}).printQueue(desk.Queue{Problem: "pilot", Cards: stubQueue()[:1]}); err != nil || strings.Contains(first.String(), "earlier") {
		t.Fatalf("a queue of first versions: %v\n%s", err, first.String())
	}

	at, checked := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC), strings.Builder{}
	busy := desk.Queue{Problem: "pilot", Cards: stubQueue()[:1], Checking: &desk.Checking{Task: "t2", For: desk.ForCard, Step: 2, Steps: 3, Since: at.Add(-time.Minute), At: at}}
	if err := (&deskCLI{stdout: &checked, now: func() time.Time { return at }}).printQueue(busy); err != nil ||
		!strings.Contains(checked.String(), "\n\nDoing now:\n  t2  the checker, for 1m: its card, run 2 of 3\n") || strings.Contains(out, "Doing now") {
		t.Fatalf("a queue while the checker writes a card: %v\n%s", err, checked.String())
	}
	busy.Checks = []desk.Checking{*busy.Checking, {Task: "t3", For: desk.ForCard, Step: 1, Steps: 7, Since: at, At: at}}
	checked.Reset()
	if err := (&deskCLI{stdout: &checked, now: func() time.Time { return at }}).printQueue(busy); err != nil ||
		!strings.Contains(checked.String(), "\n\nDoing now:\n  t2  the checker, for 1m: its card, run 2 of 3\n  t3  the checker, for under a minute: its card, run 1 of 7\n") {
		t.Fatalf("a queue while the checker writes two cards: %v\n%s", err, checked.String())
	}

	var q desk.Queue
	if err := json.Unmarshal([]byte(w.must("locks", "-problem", "pilot", "-json")), &q); err != nil || len(q.Cards) != 6 || q.Cards[0].Hash != strings.Repeat("4", 64) {
		t.Fatalf("queue as JSON %+v, %v", q, err)
	}
	if out := w.must("locks", "-problem", "pilot", "-guest", w.desk.URL); !strings.Contains(out, cardT4) || !strings.Contains(out, "checker.\n\nSTATE ") || w.lastCall().who != "" {
		t.Fatalf("a guest's queue (by %q):\n%s", w.lastCall().who, out)
	}
	if out := w.must("locks", "-problem", "quiet"); out != "No spec of problem quiet waits for a lock.\n" {
		t.Fatalf("an empty queue: %q", out)
	}
	if out := w.must("locks", "-problem", "done"); out != "No spec of problem done waits for a lock.\nYou have locked 1 of its specs, and none let a wrong hand-in through.\n" {
		t.Fatalf("an empty queue of specs locked: %q", out)
	}
	if _, _, err := w.run("locks"); err == nil || !strings.Contains(err.Error(), "-problem is required") {
		t.Fatalf("no problem: %v", err)
	}
}

// Where a problem's rules lock its specs, the queue and the card say what they
// make of each, and the queue asks nobody for a lock.
func TestDeskQueueByRules(t *testing.T) {
	q := desk.Queue{Problem: "pilot", LockAfterAttacks: 2, Cards: stubQueue()}
	for i, r := range []string{desk.RulesLock, desk.RulesAttack, desk.RulesRewrite, desk.RulesLock} {
		q.Cards[i].Rules = r
	}
	q.Cards[2].Acceptable = []desk.PassingFake{{Name: "stub"}}
	var out strings.Builder
	if err := (&deskCLI{stdout: &out}).printQueue(q); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 waiting for the checker.\nIts rules lock a task's tests: once an attack finds nothing that gets past them, or after 2 attacks at the latest. A locker can lock them before that.\n\nSTATE ",
		"\n\nThe rules lock t4, t7 within a minute or so.\n" +
			"Too few fakes ran against t5 to say how strong the tests are, so the next agent that asks for tests to attack gets them.\n" +
			"The rules send t6 back to the writer of its tests: flyerbase desk card -card CARD says what a new version has to catch or fix.\n" +
			"A lock assistant attacks each new spec before the checker writes its card: an agent takes one with flyerbase desk review -problem pilot\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the queue doesn't say %q:\n%s", want, out.String())
		}
	}
	if s := out.String(); strings.Contains(s, "desk confirm") {
		t.Errorf("the queue asks for a lock:\n%s", s)
	}

	// Nobody attacks the version that follows the last attack: it waits for the checker.
	out.Reset()
	q.CloseGaps, q.Cards[5].Closes = true, true
	if err := (&deskCLI{stdout: &out}).printQueue(q); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, ", 2 waiting for the checker.\nIts rules lock a task's tests: once an attack finds nothing that gets past them, or after 2 attacks the version that follows, which nobody attacks. "+
		"A locker can lock them before that.\n") || strings.Contains(s, "lock assistant") {
		t.Errorf("the queue of a problem that closes its gaps:\n%s", s)
	}

	for rules, want := range map[string]string{
		desk.RulesLock:    "\nThe problem's rules lock it within a minute or so.\n",
		desk.RulesAttack:  "\nToo few fakes ran against it to say how strong it is, so it waits for an attack.\n",
		desk.RulesRewrite: "\nThe problem's rules send it back to its writer.\n",
		"":                "",
	} {
		var out strings.Builder
		card := stubQueue()[0]
		card.Rules = rules
		if err := (&deskCLI{stdout: &out}).printCard(desk.CardView{QueueCard: card}); err != nil {
			t.Fatal(err)
		}
		if s := out.String(); !strings.Contains(s, want) || want == "" && strings.Contains(s, "rules") {
			t.Errorf("a card that the rules %q doesn't say %q:\n%s", rules, want, s)
		}
	}
}

func TestDeskCard(t *testing.T) {
	w := newDeskWorld(t)
	w.login()

	out := w.must("card", "-card", cardT5)
	if c := w.lastCall(); c.tool != desk.ToolCard || c.in.(desk.CardIn).Card != cardT5 {
		t.Fatalf("call %+v", c)
	}
	for _, want := range []string{
		"Card " + cardT5 + " (read its test files first) on spec s-t5 of task t5: Sign-in.",
		"t5 (problem pilot): lockable, high risk",
		"\n\nFakes that got past earlier versions of the spec, on this one: 2 caught, 2 not caught (known\uFFFD[2J, zero), 1 untested (old).\n\nThe spec locks",
		"\n\nIts lock assistants' records on this problem:\n" +
			"  cc\uFFFD[2J, gpt-5.1: attacked 4 locked specs, and 1 let a wrong hand-in through\n" +
			"  house2: attacked 1 locked spec, and none let a wrong hand-in through\n" +
			"  house3, extractor-r1: no spec it attacked is locked yet\n\n",
		"\n\nThe spec locks 1 test file. Read them before you lock it.",
		"=== calc/double_test.go (sha256 " + queueTestSHA[:12] + ", the spec's tests/double_test.go) ===\npackage calc\n",
		"\tt.Log(\"\uFFFD[2J\")\n}\n=== end of calc/double_test.go ===",
		"Lock it with: flyerbase desk confirm -problem pilot " + cardT5,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("card doesn't say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatal("card printed an escape sequence")
	}
	rec := openedPath(w.config)
	if fi, err := os.Stat(rec); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the record of opened files: %v, %v", fi, err)
	}
	o, err := loadOpened(w.config)
	if err != nil || !slices.Equal(o.Cards[cardT5].Files, []string{queueFile}) || !o.Cards[cardT5].At.Equal(w.clock()) {
		t.Fatalf("opened %+v, %v", o, err)
	}

	for card, want := range map[string]string{
		cardT6: "blocks the lock, so the spec needs a new version",
		cardT3: "A newer spec or card replaces it: see flyerbase desk locks -problem pilot",
		cardT4: "Lock it with: flyerbase desk confirm -problem pilot " + cardT4,
		cardT8: "You wrote this spec, so another of the problem's lockers locks it.",
	} {
		if out := w.must("card", "-card", card); !strings.Contains(out, want) || strings.Contains(out, "records") || strings.Contains(out, "earlier") {
			t.Fatalf("card %s doesn't say %q:\n%s", card, want, out)
		}
	}
	var v desk.CardView
	if err := json.Unmarshal([]byte(w.must("card", "-card", cardT5, "-json")), &v); err != nil || v.Files[0].Content != queueTest || v.Hash != strings.Repeat("5", 64) {
		t.Fatalf("card as JSON %+v, %v", v, err)
	}
	if _, _, err := w.run("card"); err == nil || !strings.Contains(err.Error(), "-card is required") {
		t.Fatalf("no card: %v", err)
	}
	if _, _, err := w.run("card", "-card", "nope"); !errors.Is(err, errDeskRefused) {
		t.Fatalf("an unknown card: %v", err)
	}
}

// A card on tests that an agent brought against a change says what they show, what
// the agents say, and that a person who locks them sends the change back.
func TestDeskCardAgainstAChange(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const brought = "An agent brought these tests with its objection to a change, hand-in t1-7\uFFFD[2J.\n"
	const objects = brought + "antigravity (own, gemini-3-pro) objects: Wrong for\n-3\uFFFD[2J.\n"
	const lock = "The change fails them, and they aren't the task's own.\nLock them, and they are. That turns the change down, and the next one has to pass them too:\nflyerbase desk confirm -problem pilot "
	for card, want := range map[string]string{
		cardA1: objects + "claude-code (own, claude-opus-5-6), which made the change, agrees with these tests: It says so\nin the \uFFFD[2Jitem.\n" + lock + cardA1 + "\n",
		cardA2: objects + "They show nothing wrong with it, so they count for nothing.\n",
		cardA3: objects + "house (house, gpt-5.1) DOESN'T agree with these tests: Nobody asked for that.\n" + lock + "-accept \"WHY\" " + cardA3 + "\n",
		cardA4: brought + "The change fails them, but something else blocks this card, so they count for nothing.\n",
	} {
		if out := w.must("card", "-card", card); !strings.HasSuffix(out, "\n\n"+want) || !strings.HasPrefix(out, "Card "+card+" (tests against a change) on spec ") {
			t.Errorf("card %s doesn't end with %q:\n%s", card, want, out)
		}
	}
	var out, asked string
	confirm := func(args ...string) (err error) {
		out, asked, err = w.run(append([]string{"confirm", "-problem", "pilot", "-token-file", w.userToken("bob"), "-yes"}, args...)...)
		return err
	}
	if err := confirm(cardA1); err != nil || !reflect.DeepEqual(w.lastCall().in, desk.ConfirmIn{Problem: "pilot", Cards: []desk.Confirmation{{Card: cardA1, CardHash: strings.Repeat("a", 64)}}}) {
		t.Errorf("locking them: %v, %+v", err, w.lastCall())
	}
	if !strings.Contains(asked, cardA1+"  ") || !strings.HasSuffix(asked, "it turns down hand-in t1-7\uFFFD[2J, which fails its tests\n") {
		t.Errorf("before that, it says %q", asked)
	}
	if out != "Locked 1 spec of problem pilot, so agents can take its task: t1.\n"+
		"Turned down hand-in t1-7\uFFFD[2J, https://github.com/o/r/pull/7\uFFFD[2J, which fails these tests. Task t1 waits for another change.\n" {
		t.Errorf("and after it %q", out)
	}
	if err := confirm(cardA3); err == nil || !strings.Contains(err.Error(), "as fakes got past its tests (stub)") {
		t.Errorf("locking some with a known gap: %v", err)
	}
	if err := noteOpened(w.config, cardA3, openedCard{Fakes: []string{strings.Repeat("f", 64)}, At: w.clock()}); err != nil {
		t.Fatal(err)
	}
	if err := confirm("-accept", "A review sees it.", cardA3); err != nil || !reflect.DeepEqual(w.lastCall().in, desk.ConfirmIn{Problem: "pilot", Cards: []desk.Confirmation{
		{Card: cardA3, CardHash: strings.Repeat("a", 64), Accepted: []string{strings.Repeat("f", 64)}, Why: "A review sees it."}}}) {
		t.Errorf("and accepting that: %v, %+v", err, w.lastCall())
	}
}

// A card shows the fakes that got past its tests, and -fakes saves each to
// a file of its own, exactly as the desk sent it.
func TestDeskCardFakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("card", "-card", cardT6)
	for _, want := range []string{
		"\n2 fakes got past its must-pass tests:\n\n=== stub (stub, from s-t6-a1) ===\ndiff --git a/half.go b/half.go\n+\uFFFD[2J one\n=== end of stub ===\n",
		"\n=== stub (special-case, from s-t6-a2; other tests caught it) ===\ndiff --git a/half.go b/half.go\n+two\n=== end of stub ===\n",
		"needs a new version. Save the fakes it has to catch with -fakes DIR, and try it against each:\n" +
			"flyerbase problems spec-check -spec FILE -fake DIR/stub.diff\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("card doesn't say %q:\n%s", want, out)
		}
	}

	dir := filepath.Join(t.TempDir(), "new", "fakes")
	stdout, stderr, err := w.run("card", "-card", cardT6, "-fakes", dir, "-json")
	if err != nil || !json.Valid([]byte(stdout)) || !strings.Contains(stderr, "Saved "+filepath.Join(dir, "stub.diff")+"\nSaved "+filepath.Join(dir, "stub-2.diff")+"\n") {
		t.Fatalf("%v\n%s\n%s", err, stdout, stderr)
	}
	for name, want := range map[string]string{"stub.diff": stubFakes[0].Patch, "stub-2.diff": stubFakes[1].Patch} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v; want %q", name, b, err, want)
		}
	}

	none := filepath.Join(t.TempDir(), "none")
	if _, stderr, err := w.run("card", "-card", cardT4, "-fakes", none); err != nil || !strings.Contains(stderr, "there is none to save") {
		t.Errorf("a card no fake got past: %v\n%s", err, stderr)
	}
	if out := w.must("card", "-card", cardT4); strings.Contains(out, "got past") {
		t.Errorf("card %s:\n%s", cardT4, out)
	}
	if _, err := os.Stat(none); err == nil {
		t.Error("made a directory for no fakes")
	}

	// One whose patch no longer fits says where it does.
	var said bytes.Buffer
	d := &deskCLI{stderr: &said}
	dir = t.TempDir()
	if _, err := d.saveFakes(dir, []desk.FakePatch{{Name: "stub", Base: "0123456789abcdef0123"}, {Name: "new"}}); err != nil ||
		said.String() != "Saved "+filepath.Join(dir, "stub.diff")+", which applies to commit 0123456789ab and no longer to the newest one\nSaved "+filepath.Join(dir, "new.diff")+"\n" {
		t.Errorf("%v, and it says %q", err, said.String())
	}
	for _, name := range []string{"../evil", "..", "/etc/evil", "a/b", ""} {
		if _, err := d.saveFakes(t.TempDir(), []desk.FakePatch{{Name: name}}); err == nil || !strings.Contains(err.Error(), "can't be a file's name") {
			t.Errorf("a fake named %q: %v", name, err)
		}
	}
}

// The record keeps the newest cards.
func TestDeskOpenedRecord(t *testing.T) {
	w := newDeskWorld(t)
	for i := range maxOpened + 3 {
		w.advance(1)
		if err := noteOpened(w.config, fmt.Sprintf("c%03d", i), openedCard{Files: []string{"f@x"}, At: w.clock()}); err != nil {
			t.Fatal(err)
		}
	}
	o, err := loadOpened(w.config)
	if err != nil || len(o.Cards) != maxOpened {
		t.Fatalf("kept %d, %v", len(o.Cards), err)
	}
	for _, id := range []string{"c000", "c001", "c002"} {
		if _, ok := o.Cards[id]; ok {
			t.Fatalf("kept the oldest card %s", id)
		}
	}
	if _, ok := o.Cards[fmt.Sprintf("c%03d", maxOpened+2)]; !ok {
		t.Fatal("lost the newest card")
	}
}

func TestDeskConfirm(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	confirmIn := func() desk.ConfirmIn {
		t.Helper()
		c := w.lastCall()
		if c.tool != desk.ToolConfirm || c.who != "olivia" {
			t.Fatalf("last call %+v", c)
		}
		return c.in.(desk.ConfirmIn)
	}
	refused := func(want string, args ...string) {
		t.Helper()
		before := w.callsTo(desk.ToolConfirm)
		_, _, err := w.run(append([]string{"confirm"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("confirm %v: %v, want %q", args, err, want)
		}
		if w.callsTo(desk.ToolConfirm) != before {
			t.Fatalf("confirm %v locked something", args)
		}
	}

	refused("-problem is required", "-yes", "-token-file", olivia, cardT4)
	refused("name the cards to lock, or pass -ready", "-problem", "pilot", "-yes", "-token-file", olivia)
	agentToken := w.file("agent.token", w.saved().AccessToken)
	refused("only a person does this", "-problem", "pilot", "-yes", "-token-file", agentToken, cardT4)
	refused("would come from stdin", "-problem", "pilot", "-token-file", "-", cardT4)

	// -ready locks every ready card but the person's own, as the person.
	out, errOut, err := w.run("confirm", "-problem", "pilot", "-ready", "-yes", "-note", "batch one", "-token-file", olivia)
	if err != nil {
		t.Fatalf("confirm -ready: %v\n%s", err, errOut)
	}
	if in := confirmIn(); in.Problem != "pilot" || in.Note != "batch one" ||
		!slices.EqualFunc(in.Cards, []desk.Confirmation{{Card: cardT4, CardHash: strings.Repeat("4", 64)}}, func(a, b desk.Confirmation) bool {
			return a.Card == b.Card && a.CardHash == b.CardHash && len(a.Opened) == len(b.Opened)
		}) {
		t.Fatalf("confirmed %+v", in)
	}
	for _, want := range []string{"Leaving out task t7: you wrote its spec", "Lock 1 spec of problem pilot as olivia:", cardT4} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("confirm didn't say %q:\n%s", want, errOut)
		}
	}
	if out != "Locked 1 spec of problem pilot, so agents can take its task: t4.\n" {
		t.Fatalf("out %q", out)
	}
	// The person's token was used for that call and kept nowhere.
	tok, err := os.ReadFile(olivia)
	if err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(filepath.Dir(w.config), func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), strings.TrimSpace(string(tok))) {
				t.Errorf("%s keeps the person's token", p)
			}
		}
		return nil
	})

	refused("you wrote spec s-t7", "-problem", "pilot", "-yes", "-token-file", olivia, cardT7)
	refused("card "+cardT6+" blocks the lock", "-problem", "pilot", "-yes", "-token-file", olivia, cardT6)
	refused("card "+cardT3+" is out of date", "-problem", "pilot", "-yes", "-token-file", olivia, cardT3)
	refused("is for problem pub, not pilot", "-problem", "pilot", "-yes", "-token-file", olivia, cardPb)
	// A high-risk card is locked once card has shown its test files.
	refused("read its test files first with flyerbase desk card -card "+cardT5, "-problem", "pilot", "-yes", "-token-file", olivia, cardT5)
	w.must("card", "-card", cardT5)

	// Asked, a person who doesn't say yes locks nothing.
	before := w.callsTo(desk.ToolConfirm)
	for _, answer := range []string{"", "n\n", "nope\n"} {
		out, errOut, err := w.runIn(answer, "confirm", "-problem", "pilot", "-token-file", olivia, cardT5)
		if err != nil || out != "Locked nothing.\n" || !strings.Contains(errOut, "Lock them? [y/N]") || !strings.Contains(errOut, "you opened its 1 test file") {
			t.Fatalf("answering %q: %v %q %q", answer, err, out, errOut)
		}
	}
	if w.callsTo(desk.ToolConfirm) != before {
		t.Fatal("locked without a yes")
	}
	if _, _, err := w.runIn("Yes\n", "confirm", "-problem", "pilot", "-token-file", olivia, cardT5, cardT5); err != nil {
		t.Fatal(err)
	}
	if in := confirmIn(); len(in.Cards) != 1 || in.Cards[0].Card != cardT5 || !slices.Equal(in.Cards[0].Opened, []string{queueFile}) {
		t.Fatalf("confirmed %+v", in)
	}

	// A card locked already is said to be; the desk's refusal exits 3.
	if out := w.must("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, "-json", cardT5); !strings.Contains(out, `"already": [`) {
		t.Fatalf("again: %s", out)
	}
	if out := w.must("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, cardT5, cardT4); out != "You had locked these already: t5, t4.\n" {
		t.Fatalf("again: %q", out)
	}
	if _, _, err := w.run("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, "-note", "stale", cardT7+"x"); !errors.Is(err, errDeskRefused) {
		t.Fatalf("an unknown card: %v", err)
	}
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(string(tok))
	if _, _, err := w.run("confirm", "-problem", "pilot", "-yes", "-note", "stale", cardT4); !errors.Is(err, errDeskRefused) {
		t.Fatalf("the desk's refusal: %v", err)
	}
	if out := w.must("confirm", "-problem", "pilot", "-ready", "-yes"); out != "Nothing to lock: no card of problem pilot is ready for you.\n" {
		t.Fatalf("nothing ready: %q", out)
	}

	// A lapsed token is said to be.
	w.advance(20 * time.Minute)
	if _, _, err := w.run("confirm", "-problem", "pilot", "-ready", "-yes"); err == nil || !strings.Contains(err.Error(), "may have lapsed") {
		t.Fatalf("a lapsed token: %v", err)
	}
}

// With no agent signed in, -desk names the desk.
func TestDeskConfirmNamesTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	olivia := w.userToken("olivia")
	if _, _, err := w.run("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, cardT4); err == nil || !strings.Contains(err.Error(), "name the desk with -desk") {
		t.Fatalf("no desk: %v", err)
	}
	if _, _, err := w.run("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, "-desk", "http://desk.example.test", cardT4); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("a plain http desk: %v", err)
	}
	if out := w.must("confirm", "-problem", "pilot", "-yes", "-token-file", olivia, "-desk", w.desk.URL, cardT4); !strings.Contains(out, "Locked 1 spec") {
		t.Fatalf("out %q", out)
	}
}

func TestPersonOf(t *testing.T) {
	enc := func(claims string) string {
		return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
	}
	for tok, want := range map[string]string{
		enc(`{"sub":"olivia","kind":"user"}`):                     "olivia",
		enc(`{"sub":"olivia"}`):                                   "olivia",
		enc(`{"sub":"client:claude-code:olivia","kind":"agent"}`): "a token for agent",
		enc(`{"sub":"client:claude-code:olivia"}`):                "a token for an agent",
		enc(`{"sub":"firebase-bridge","kind":"workload"}`):        "a token for workload",
		enc(`{"kind":"user"}`):                                    "names nobody",
		"e30.!!.sig":                                              "your Flyerbase token:",
		"opaque":                                                  "isn't a JWT",
	} {
		got, err := personOf(tok)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, want) {
			t.Errorf("personOf(%s) = %q, want %q", tok, got, want)
		}
	}
}

// diff prints a change that was handed in without a pull request byte for byte, so that a
// file of it goes on its base with git apply.
func TestDeskDiff(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out, errOut, err := w.run("diff", "-handin", "board:t1-7")
	if err != nil || out != "+a\x1b[2Jb\n" || !strings.Contains(errOut, "commit abc") {
		t.Fatalf("diff printed %q and %q, %v", out, errOut, err)
	}
	if c := w.lastCall(); c.tool != desk.ToolDiff || c.in != (desk.DiffIn{Handin: "board:t1-7"}) {
		t.Fatalf("call %+v", c)
	}
	var d beta.Diff
	if err := json.Unmarshal([]byte(w.must("diff", "-handin", "t1-7", "-json")), &d); err != nil || d.Base != "abc" || d.Diff != "+a\x1b[2Jb" {
		t.Fatalf("diff -json: %+v, %v", d, err)
	}
	if _, _, err := w.run("diff"); err == nil || !strings.Contains(err.Error(), "-handin is required") {
		t.Fatalf("diff without a hand-in: %v", err)
	}
}
