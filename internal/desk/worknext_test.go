package desk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/query"
)

// about is the task that some work is about.
func (o WorkOut) about(t *testing.T) string {
	t.Helper()
	in := map[string]string{}
	if o.Attack != nil {
		in[WorkAttack] = o.Attack.Review.Task
	}
	if o.Read != nil {
		in[WorkRead] = o.Read.Change.Task
	}
	if o.Judge != nil {
		in[WorkJudge] = o.Judge.Objection.Task
	}
	if o.Split != nil {
		in[WorkSplit] = o.Split.Item.Task
	}
	if o.Change != nil {
		in[WorkChange] = o.Change.Lease.Task
	}
	if o.Tests != nil {
		in[WorkTests] = o.Tests.Lease.Task
	}
	if len(in) != 1 || in[o.Kind] == "" {
		t.Fatalf("it is %q, with %v", o.Kind, in)
	}
	return in[o.Kind]
}

// noWork wants the desk to have no work for the caller, and to say exactly this.
func noWork(t *testing.T, cs *mcp.ClientSession, in WorkIn, want string) {
	t.Helper()
	if text, refused := call(t, cs, ToolWorkNext, in, nil); !refused || text != want {
		t.Fatalf("refused %v with %q, want %q", refused, text, want)
	}
}

// Two agents of a person need nobody to tell them what to do. Each asks for
// work, whatever there is, and the desk has each do what the other may not, until
// both items have tests that hold.
func TestWorkNext(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0")
	url, sessions := w.mcpURL(), map[own]*mcp.ClientSession{}
	for _, o := range []own{oliviasClaude, oliviasGemini} {
		claims := o.claims()
		sessions[o] = connect(t, url, &claims)
	}
	gets := func(o own, kind, task string) WorkOut {
		t.Helper()
		var out WorkOut
		must(t, sessions[o], ToolWorkNext, WorkIn{Problem: "auto", Files: true}, &out)
		if got := out.about(t); out.Kind != kind || got != task {
			t.Fatalf("%s gets %s of %s, want %s of %s", o.client, out.Kind, got, kind, task)
		}
		w.advance(time.Second)
		return out
	}
	is := func(o own, doing, task string) AgentStatus {
		t.Helper()
		return w.agentIs("auto", o.caller(), func(a AgentStatus) bool { return a.Doing == doing && a.Task == task })
	}
	adds := func(task string) {
		t.Helper()
		w.write(olivia, create("tasks/"+task, map[string]any{"problem": "auto", "title": "Task " + task, "wants": "Double is right for " + task + " too.",
			"contentHash": sum(task), "status": "open", "createdAt": stamp(w.now())}))
	}
	publishes := func(o own, task, id string) string {
		t.Helper()
		var p Published
		must(t, sessions[o], ToolPublish, PublishIn{Problem: "auto", Spec: specBody("auto", task) + "# " + id + "\n", Files: testFiles()}, &p)
		w.written("specs/" + p.Spec)
		return p.Spec
	}

	first := gets(oliviasClaude, WorkTests, "a1").Tests
	if first.Lease.For != ForTests || first.Then != WriteThen || first.Files[SpecFile] == "" || !strings.Contains(first.Brief, "\nWhy it needs tests: ") {
		t.Fatalf("what it gets to write tests: %s", mustJSON(t, first))
	}
	is(oliviasClaude, DoingWrite, "a1")
	gets(oliviasGemini, WorkTests, "a2")
	if again := gets(oliviasClaude, WorkTests, "a1").Tests; !again.Lease.ClaimedAt.Equal(first.Lease.ClaimedAt) {
		t.Fatalf("it gets a1 anew: %+v, not %+v", again.Lease, first.Lease)
	}

	one := publishes(oliviasClaude, "a1", "one")
	until := w.now().Add(time.Hour).UTC().Truncate(time.Second)
	noWork(t, sessions[oliviasClaude], WorkIn{Problem: "auto", Until: until}, "no work for you on problem auto now: "+
		"no spec waits for a lock assistant that you may attack: 1 waits, but you drafted it; "+
		"no task is ready: of its open tasks, 2 have no locked tests yet; "+
		"no task needs tests: of its open tasks, 1 has somebody on its tests, 1 has tests that wait to be attacked, checked or locked")
	if a := is(oliviasClaude, DoingWaitWork, ""); a.Last.Did != DidFindNoWork || !a.Until.Equal(until) {
		t.Fatalf("while it waits: %s", mustJSON(t, a))
	}
	two := publishes(oliviasGemini, "a2", "two")
	if out := gets(oliviasGemini, WorkAttack, "a1").Attack; out.Review.Spec != one || out.Then != ReviewThen || len(out.Review.Files) == 0 || !strings.Contains(out.Brief, "Double returns twice its argument.") {
		t.Fatalf("what it gets to attack: %s", mustJSON(t, out))
	}
	is(oliviasGemini, DoingAttack, "a1")
	gets(oliviasClaude, WorkAttack, "a2")
	gets(oliviasGemini, WorkAttack, "a1") // until it has recorded its attack

	w.tries(oliviasGemini.assistant(), one, "a", "b", "c")
	w.checked("a1", one, nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	adds("a4") // whose tests can wait: a1 is nearer to being done
	change := gets(oliviasGemini, WorkChange, "a1").Change
	if change.Lease.For != "" || change.Files[SpecFile] == "" || !strings.HasPrefix(change.Then, "Keep your lease while you work: flyerbase desk heartbeat -task TASK -keep does that from the background. ") {
		t.Fatalf("what it gets to make the change: %s", mustJSON(t, change))
	}
	is(oliviasGemini, DoingTask, "a1")

	// The other one got a wrong fix past a2's tests, and may write better ones.
	w.tries(oliviasClaude.assistant(), two, "d", "e", "f")
	w.checked("a2", two, map[string]string{"d": "passes"})
	better := gets(oliviasClaude, WorkTests, "a2").Tests
	if len(better.Fakes) != 1 || better.Fakes[0].Name != "d" {
		t.Fatalf("what the next version of a2's tests has to catch: %+v", better.Fakes)
	}
	// Who has a task gets that one back, whatever else there is.
	adds("a3")
	w.draft("a3", "three")
	if again := gets(oliviasGemini, WorkChange, "a1").Change; !again.Lease.ClaimedAt.Equal(change.Lease.ClaimedAt) {
		t.Fatalf("it gets a1 anew: %+v, not %+v", again.Lease, change.Lease)
	}
	gets(oliviasClaude, WorkTests, "a2")
	publishes(oliviasClaude, "a2", "better")
	must(t, sessions[oliviasGemini], ToolRelease, ReleaseIn{Task: "a1", Why: WhyOutOfTime}, nil)
	w.written("releases/" + change.Lease.attemptID())
	gets(oliviasGemini, WorkAttack, "a3")
}

// Everyone gets the kinds of work that they may do, and hears why there is none
// of those. Someone who may do nothing at all isn't noted as waiting.
func TestWorkNextOnlyWhatOneMay(t *testing.T) {
	w := itemWorld(t)
	url := w.mcpURL()
	w.closed("a0")
	w.draft("a1", "one") // by a house agent on a model of anthropic's
	reviewer := caller.Claims{Sub: "reviewer", Kind: "agent", AgentRev: "gemini-3-pro", ActOnBehalf: "alice", Scope: "problems:read problems:review"}
	reader := caller.Claims{Sub: "reader", Kind: "agent", AgentRev: "gemini-3-pro", ActOnBehalf: "alice", Scope: "problems:read"}
	eve := own{"codex", "eve", "gpt-5.1"}.claims()
	strange := own{"other", "olivia", "llm-7"}

	var out WorkOut
	must(t, connect(t, url, &reviewer), ToolWorkNext, WorkIn{Problem: "auto"}, &out)
	if got := out.about(t); out.Kind != WorkAttack || got != "a1" {
		t.Fatalf("who only attacks gets %s of %s", out.Kind, got)
	}
	noWork(t, connect(t, url, &reviewer), WorkIn{Problem: "auto", Skip: []string{"one"}}, "no work for you on problem auto now: "+
		"no spec waits for a lock assistant but the 1 you skipped; not allowed: agent reviewer needs the desk scope, or problems:read and problems:handin, to take tasks; "+
		"not allowed: agent reviewer needs the desk scope, or problems:read and problems:spec, to publish a spec")
	// A person reads tests and locks them, and gets none to attack.
	var asks WorkOut
	must(t, connect(t, url, &asOlivia), ToolWorkNext, WorkIn{Problem: "auto"}, &asks)
	if got := asks.about(t); asks.Kind != WorkTests || got != "a2" || asks.Tests.Files != nil {
		t.Fatalf("a person gets %s of %s: %s", asks.Kind, got, mustJSON(t, asks))
	}
	// The rules count nothing from a model whose family isn't known, so all that is
	// left for it is to make a change.
	w.returns(Caller{Person: "olivia"}, "a2", WhyOutOfTime, "")
	const none = "no task is ready: of its open tasks, 2 have no locked tests yet"
	strangeClaims := strange.claims()
	noWork(t, connect(t, url, &strangeClaims), WorkIn{Problem: "auto", Skip: []string{"one"}}, "no work for you on problem auto now: "+
		"no spec waits for a lock assistant that you may attack: this problem's rules only count an attack from a model whose family they know, and yours (llm-7) names none; "+none+
		"; not allowed: problem auto's rules lock tests once a model of another family than their writer's has attacked them, and yours (llm-7) names no family that they know, so they would lock none of yours")
	w.agentIs("auto", strange.caller(), func(a AgentStatus) bool { return a.Last.Did == DidFindNoWork })
	w.toWrite(bobsHelper.caller(), "a2")
	noWork(t, connect(t, url, &asOlivia), WorkIn{Problem: "auto"}, "no work for you on problem auto now: "+none+
		"; no task needs tests: of its open tasks, 1 has somebody on its tests, 1 has tests that wait to be attacked, checked or locked")

	refused(t, connect(t, url, nil), ToolWorkNext, WorkIn{Problem: "auto"}, ErrSignIn.Error())
	noWork(t, connect(t, url, &eve), WorkIn{Problem: "auto"}, "not allowed: client:codex:eve for eve doesn't work on problem auto; its owner adds members")
	noWork(t, connect(t, url, &reader), WorkIn{Problem: "auto"}, "not allowed: agent reader needs the desk scope, or problems:read and problems:spec, to publish a spec")
	docs, err := w.desk.Data.QueryLatest(context.Background(), query.Query{Collection: "presence", Where: []query.Filter{{Field: "problem", Op: "==", Value: "auto"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		checkSchema(t, "presence", doc.Data)
		if a := presenceOf(doc); a.agent == "reader" || a.holder == "eve" {
			t.Errorf("%s is noted: %+v", a.agent, a)
		}
	}
}

// Once a problem's tokens are spent, there is nothing new of any kind. The desk says
// so, and that is no reason to wait.
func TestWorkNextOverBudget(t *testing.T) {
	w := itemWorld(t)
	w.draft("a1", "one")
	w.write(olivia, update("problems/auto", map[string]any{"budget": 1000}))
	c := bobsHelper.caller()
	w.toWrite(c, "a2")
	if _, err := w.desk.Release(context.Background(), c, "a2", WhyOutOfTime, "", 1000); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	claims := oliviasGemini.claims()
	cs := connect(t, w.mcpURL(), &claims)
	noWork(t, cs, WorkIn{Problem: "auto"}, "over budget: problem auto has spent 1000 of its 1000 tokens; its owner can raise its budget")
	for _, c := range []struct {
		tool string
		in   any
		did  string
	}{{ToolWorkNext, nil, DidFindNoWork}, {ToolNext, NextIn{Problem: "auto"}, DidFindNoTask}, {ToolWriteNext, WriteIn{Problem: "auto"}, DidFindNoItem},
		{ToolReviewNext, ReviewIn{Problem: "auto"}, DidFindNoTests}} {
		if c.in != nil {
			refused(t, cs, c.tool, c.in, ErrOverBudget.Error())
		}
		w.agentIs("auto", oliviasGemini.caller(), func(a AgentStatus) bool { return a.Last.Did == c.did })
	}
}

// Whoever has as many tasks as they may hears that once, and an error that has
// nothing to do with what there is to do comes out as it is.
func TestWorkNextRefusals(t *testing.T) {
	w := itemWorld(t)
	w.write(olivia, update("problems/auto", map[string]any{"maxLeases": 1}))
	w.locked("a1", "one") // so that there is a change to make as well
	w.toWrite(bobsHelper.caller(), "a2")
	claims := own{"codex", "bob", "gpt-5.1"}.claims()
	cs := connect(t, w.mcpURL(), &claims)
	noWork(t, cs, WorkIn{Problem: "auto"}, "no work for you on problem auto now: no spec waits for a lock assistant; "+
		"at the lease limit: client:codex:bob for bob holds 1 leases on problem auto, its limit; finish or give one back")

	// Where people lock, an only locker's agent writes no tests, since nobody could
	// lock them, and takes tasks all the same.
	w.advance(time.Second)
	claims = oliviasClaude.claims()
	hers := connect(t, w.mcpURL(), &claims)
	var out WorkOut
	must(t, hers, ToolWorkNext, WorkIn{Problem: "p1", Skip: []string{"s-t2"}}, &out)
	if got := out.about(t); out.Kind != WorkChange || got != "t1" {
		t.Fatalf("it gets %s of %s", out.Kind, got)
	}
	w.giveBack(oliviasClaude.caller(), "t1", WhyOutOfTime, "")
	w.next(oliviasGemini.caller())
	w.next(bob)
	noWork(t, hers, WorkIn{Problem: "p1", Skip: []string{"s-t2"}}, "no work for you on problem p1 now: no spec waits for a lock assistant but the 1 you skipped; "+
		"no task is ready: of its open tasks, 1 has no locked tests yet, 2 are being worked on; "+
		"nobody could lock it: you would be the spec's writer, and you are problem p1's only locker, and nobody locks a spec they wrote; publish it as one of the problem's house agents, or have its owner add a locker")

	w.desk.Data = w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		return strings.Contains(string(body), `"collection":"attacks"`)
	}}).Data
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolWorkNext, Arguments: WorkIn{Problem: "auto"}})
	if err == nil || strings.Contains(err.Error(), ErrNoWork.Error()) {
		t.Fatalf("while the desk can't read the attacks: %+v, %v, want an error that isn't the tool's", res, err)
	}
}

// An agent that waits for any kind of work comes for a task that needs tests as
// well, unless it may write none.
func TestWaitingForWorkIsWaitingForItems(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.clock = w.logged("tasks/a0").Add(WriteWithin + time.Second)
	turn := func(when, want string) {
		t.Helper()
		if ts, _ := w.auto("a0"); len(ts.Attention) != 1 || ts.Attention[0].Turn != want {
			t.Fatalf("%s, a0 needs %s", when, mustJSON(t, ts.Attention))
		}
	}
	turn("while nobody waits", "")
	strange := own{"other", "olivia", "llm-7"}
	w.desk.Visited(ctx, strange.caller(), "auto", Visit{Did: DidFindNoWork, Until: w.now().Add(time.Hour)})
	turn("while one waits that may write none", "")
	w.desk.Visited(ctx, oliviasClaude.caller(), "auto", Visit{Did: DidFindNoWork})
	turn("once one that may has asked, and doesn't say that it waits", "")
	w.desk.Visited(ctx, oliviasClaude.caller(), "auto", Visit{Did: DidFindNoWork, Until: w.now().Add(time.Hour)})
	turn("while one waits that may", TurnWriter)
	w.advance(8 * time.Minute)
	turn("once that one hasn't asked again", "")
}

// While an agent attacks a spec's tests, nobody else gets them to attack, for a
// while. It gets them back itself.
func TestReviewNextLeavesWhatOthersAttack(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	first, second, alicesGemini := oliviasGemini, own{"codex", "bob", "gpt-5.1"}, own{"antigravity", "alice", "gemini-3-pro"}
	takes := func(o own, want string) {
		t.Helper()
		r, err := w.reviewOf(o.assistant())
		if err != nil || r.Spec != want {
			t.Fatalf("%s gets %+v, %v; want %s", o.client, r, err, want)
		}
		w.desk.Visited(ctx, o.caller(), "auto", Visit{Did: DidTakeTests, Task: r.Task, Spec: r.Spec})
		w.advance(time.Second)
	}
	none := func(o own, want string) {
		t.Helper()
		if r, err := w.reviewOf(o.assistant()); !errors.Is(err, ErrNoReview) || err.Error() != "no spec waits for a lock assistant on problem auto"+want {
			t.Fatalf("%s gets %+v, %v; want %q", o.client, r, err, want)
		}
	}
	takes(first, "one")
	none(second, ", and another agent is attacking one right now")
	none(own{"claude-2", "olivia", "claude-opus-5-6"}, " that you may attack: 1 waits, but you run a model of its writer's family (anthropic)")
	w.draft("a2", "two")
	takes(first, "one")
	takes(second, "two")
	none(alicesGemini, ", and other agents are attacking 2 right now")
	// On another model, it is still the same agent.
	first.model = "gemini-4-pro"
	takes(first, "one")

	w.advance(29 * time.Minute)
	none(alicesGemini, ", and other agents are attacking 2 right now")
	w.advance(time.Minute)
	takes(alicesGemini, "one")
}

// Agents that wait all ask again at the moment at which there is something new for them.
// What needs doing once goes to one of them, also if the others have read the board before
// that one got it.
func TestWorkGoesToOneAgent(t *testing.T) {
	for _, c := range []struct {
		kind  string
		begin func(w *world)
		on    string // the task that the work is about
		none  string // what the slower agent hears
	}{
		{WorkAttack, func(w *world) { w.draft("a1", "one") }, "a1", "no spec waits for a lock assistant, and another agent is attacking one right now"},
		{WorkRead, func(w *world) {
			w.locked("a1", "one")
			w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
		}, "a1", "no change waits for you to read it: of those that passed and wait for a release, 1 is with another agent, who reads it"},
		{WorkJudge, func(w *world) {
			w.locked("a1", "one")
			id := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
			w.triedOn("a1", w.founds(own{"mistral", "olivia", "mistral-large-3"}.assistant(), id, objecting("a1", "one", "TestSeven")).Test.Spec, nil)
		}, "a1", "no objection waits for you to judge it: of those with tests that the change fails, 1 is with another agent, who judges it"},
		{WorkSplit, func(w *world) {
			w.closed("a1")
			// One that has judged what somebody else would make it in before.
			w.desk.Visited(context.Background(), own{"antigravity", "alice", "gemini-3-pro"}.caller(), "auto", Visit{Did: DidTakeSplit, Task: "a0"})
			w.advance(time.Second)
			w.toWrite(alicesOpus.caller(), "a0")
			w.names(alicesOpus.caller(), "a0", "The page is the most work.", three...)
			w.advance(time.Second)
		}, "a0", "no parts of an item wait for you to judge them: of the items that wait for a yes to their parts, 1 is with another agent, who judges its parts"},
	} {
		t.Run(c.kind, func(t *testing.T) {
			w := itemWorld(t)
			w.closed("a2")
			c.begin(w)
			asks := func(url string, o own) *mcp.ClientSession { claims := o.claims(); return connect(t, url, &claims) }
			in := WorkIn{Problem: "auto", Kinds: []string{c.kind}}
			faster := asks(w.mcpURL(), oliviasGemini)

			// The slower one's desk is about to note that it has it when the faster one gets it.
			gets := func() {
				var out WorkOut
				must(t, faster, ToolWorkNext, in, &out)
				if out.Kind != c.kind || out.about(t) != c.on {
					t.Errorf("the faster one gets %s", mustJSON(t, out))
				}
			}
			var looks int
			w.desk = w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
				if bytes.Contains(body, []byte(`"collection":"presence"`)) && bytes.Contains(body, []byte(`"consistency":"strong"`)) {
					if looks++; looks == 1 {
						gets()
					}
				}
				return false
			}})
			slower := asks(w.mcpURL(), own{"codex", "bob", "gpt-5.1"})
			noWork(t, slower, in, "no work for you on problem auto now: "+c.none)
			if looks != 1 {
				t.Fatalf("it looked at who has what %d times", looks)
			}
			gets()
		})
	}
}

// An agent that others were faster than each time doesn't get what they have, and hears
// that there is none of it now.
func TestOthersWereFaster(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	for did, none := range map[string]string{
		DidTakeTests:  "no spec waits for a lock assistant",
		DidTakeChange: "no change waits for you to read it",
		DidTakeProof:  "no objection waits for you to judge it",
		DidTakeSplit:  "no parts of an item wait for you to judge them",
	} {
		has := func(task string) (Visit, time.Time) { return Visit{Did: did, Task: task}, time.Time{} }
		found := 0
		got, err := giveOne(ctx, w.desk, oliviasGemini.assistant(), "auto", func() (string, error) {
			found++
			task := fmt.Sprint(did, "-", found)
			v, _ := has(task)
			w.desk.Visited(ctx, codex.caller(), "auto", v)
			return task, nil
		}, has)
		if want := none + " on problem auto: other agents were faster, 4 times in a row. Ask again"; got != "" || !noneNow(err) || err.Error() != want || found != 4 {
			t.Fatalf("it gets %q, %v after %d; want %q", got, err, found, want)
		}
	}
}
