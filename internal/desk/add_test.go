package desk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// half is something that a person wants of problem p1.
var half = problems.Item{Title: "Double a number", Wants: "When I double a number,\nI get twice that number."}

// oliviasAgent is an agent that olivia, who owns p1, lets plan.
var oliviasAgent = caller.Claims{Sub: "client:claude-code:olivia", Kind: "agent", AgentRev: "claude-opus-5-6", ActOnBehalf: "olivia", Scope: "desk problems:plan", Hops: 1}

func (w *world) add(claims caller.Claims, c Caller, name string, it problems.Item) (Added, error) {
	return w.desk.Add(context.Background(), as(w.url, claims), c, "p1", name, it)
}

// What a person asks for becomes a task that waits for its tests, and their
// words go with it: to whoever writes the tests, attacks them, makes the
// change and approves it.
func TestAdd(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	asks := Caller{Person: "olivia"}
	w.track()
	want := Added{Problem: "p1", Task: "double-a-number", Title: half.Title, New: true}
	if a, err := w.add(asOlivia, asks, "", half); err != nil || a != want {
		t.Fatalf("added %+v, %v; want %+v", a, err, want)
	}
	task := w.get("tasks/double-a-number")
	if !reflect.DeepEqual(task, map[string]any{"problem": "p1", "title": half.Title, "wants": half.Wants, "status": "open",
		"contentHash": sum(half.Wants), "createdAt": stamp(w.clock), "by": "olivia"}) {
		t.Errorf("task %v", task)
	}
	checkSchema(t, "tasks", task)
	ts := taskIn(t, w.feed(&asOlivia, asks, "p1", nil), "double-a-number")
	if ts.Wants != half.Wants || ts.State != StateNoLock || ts.Spec != "" || reasons(ts) != NeedsSpec {
		t.Errorf("on the board: %s", mustJSON(t, ts))
	}
	if f, _ := w.track(); f.Tasks["double-a-number"].State != StateNoLock {
		t.Errorf("the live feed has %+v", f.Tasks["double-a-number"])
	}

	// Its tests are published under its name, and it keeps its own title.
	body := strings.Replace(specBody("p1", "double-a-number"), "  problem: p1\n", "  problem: p1\n  title: Doubling\n", 1)
	p, err := w.publish(planning, houseCaller, body)
	if err != nil || !p.New || p.NewTask || p.Title != half.Title {
		t.Fatalf("published %+v, %v", p, err)
	}
	r, err := w.review(bobsAssistant, "s-t2")
	if err != nil || r.Spec != p.Spec || r.Wants != half.Wants || !strings.Contains(r.Render(), "\nAsked for: When I double a number,\n    I get twice that number.\nObjective: ") {
		t.Fatalf("whoever attacks them reads %+v, %v", r, err)
	}
	card := w.attacked("double-a-number", p.Spec, body, bobsAssistant)
	if v, err := w.desk.Card(ctx, as(w.url, asOlivia), "olivia", card); err != nil || v.Wants != half.Wants {
		t.Fatalf("whoever locks them reads %q, %v", v.Wants, err)
	}
	w.confirm(asOlivia, card)
	b, err := w.desk.Brief(ctx, as(w.url, asAlice), "p1", "double-a-number")
	if err != nil || b.Wants != half.Wants || !strings.Contains(b.Render(), "\nAsked for: When I double a number,\n    I get twice that number.\nObjective: ") {
		t.Fatalf("whoever makes the change reads %+v, %v", b, err)
	}
	w.write(olivia, update("tasks/t1", map[string]any{"status": "closed"}), update("tasks/t3", map[string]any{"status": "closed"}))
	l := w.next(alice)
	if l.Task != "double-a-number" {
		t.Fatalf("alice got %+v", l)
	}
	w.passed(l, "https://github.com/o/r/pull/7")
	if c := w.changes(asOlivia, "olivia").Changes; len(c) != 1 || c[0].Wants != half.Wants {
		t.Fatalf("whoever approves it reads %+v", c)
	}
	// Nobody changes the words after that, and tasks that came with their
	// tests have none.
	if _, err := as(w.url, olivia).Commit(ctx, update("tasks/double-a-number", map[string]any{"wants": "Three times that."})); status(err) != http.StatusForbidden {
		t.Errorf("olivia changes her words: %v", err)
	}
	if b, err := w.desk.Brief(ctx, as(w.url, asAlice), "p1", "t1"); err != nil || b.Wants != "" || strings.Contains(b.Render(), "Asked for") {
		t.Errorf("a task without: %q, %v", b.Wants, err)
	}
}

// A task's name comes from the title, or from whoever adds it. The same words
// again add nothing, and other words never take their place.
func TestAddNames(t *testing.T) {
	w := newWorld(t)
	asks := Caller{Person: "olivia"}
	other := problems.Item{Title: half.Title, Wants: "It is quick, too."}
	added := func(step, name string, it problems.Item, task string, isNew bool) {
		t.Helper()
		a, err := w.add(asOlivia, asks, name, it)
		if want := (Added{Problem: "p1", Task: task, Title: half.Title, New: isNew}); err != nil || a != want {
			t.Fatalf("%s: %+v, %v; want %+v", step, a, err, want)
		}
	}
	taken := func(step, name string, it problems.Item, want string) {
		t.Helper()
		if a, err := w.add(asOlivia, asks, name, it); !errors.Is(err, ErrTaken) || !strings.Contains(err.Error(), want) || a != (Added{}) {
			t.Fatalf("%s: %+v, %v, want an error saying %q", step, a, err, want)
		}
	}
	added("an item", "", half, "double-a-number", true)
	added("the same again", "", half, "double-a-number", false)
	added("the same by name", "double-a-number", half, "double-a-number", false)
	added("another with the same title", "", other, "double-a-number-2", true)
	added("that one again", "", other, "double-a-number-2", false)
	added("the first again", "", half, "double-a-number", false)
	taken("other words under its name", "double-a-number", other,
		"task double-a-number asks for something else, and what a task asks for never changes, since somebody may be working by it. Ask for this under another name")
	w.waitFor(w.desk.Data, "tasks", "problem", "p1", 5)

	// Whoever asks again for what is done wants it again. By its name, it is
	// the done one: a job that adds every item goes on past it.
	w.write(olivia, update("tasks/double-a-number", map[string]any{"status": "done"}), update("tasks/double-a-number-2", map[string]any{"status": "closed"}))
	added("once it is done", "", half, "double-a-number-3", true)
	added("the done one by name", "double-a-number", half, "double-a-number", false)

	// A name of one's own, and names that others have.
	added("with a name", "twice", half, "twice", true)
	taken("another problem's task", "pt1", half, "a task of another problem on this desk is called pt1")
	if a, err := w.add(asOlivia, asks, "Twice!", half); err == nil || !strings.Contains(err.Error(), `"Twice!" is not a task's name`) || a != (Added{}) {
		t.Errorf("not a name: %+v, %v", a, err)
	}
	// A task that was published with its tests, before its item was written.
	if a, err := w.add(asOlivia, asks, "t1", half); err != nil || a != (Added{Problem: "p1", Task: "t1", Title: "Task t1"}) {
		t.Errorf("a task that has its tests: %+v, %v", a, err)
	}
	if _, ok := w.get("tasks/t1")["wants"]; ok {
		t.Error("its item was added to it")
	}
	if a, err := w.add(asOlivia, asks, "", problems.Item{Title: "T1", Wants: "Something new."}); err != nil || a.Task != "t1-2" || !a.New {
		t.Errorf("a title that gives its name: %+v, %v", a, err)
	}

	// The names of one title run out.
	var same []dataapi.BatchWrite
	for i := range maxSameNames {
		name := "again"
		if i > 0 {
			name = fmt.Sprintf("again-%d", i+1)
		}
		same = append(same, create("tasks/"+name, map[string]any{"problem": "p1", "title": "Again", "contentHash": sum(name), "status": "open", "createdAt": stamp(w.clock)}))
	}
	w.write(olivia, same...)
	if a, err := w.add(asOlivia, asks, "", problems.Item{Title: "Again", Wants: "Once more."}); err == nil || a != (Added{}) ||
		!strings.Contains(err.Error(), "the desk has 50 tasks whose title gives the name again: say more in the title, or name the task yourself") {
		t.Errorf("the fifty-first: %+v, %v", a, err)
	}
}

// The owner says what a problem needs, and so does an agent that may plan for
// them, or as one of the problem's house agents.
func TestWhoAdds(t *testing.T) {
	w := newWorld(t)
	for i, c := range []struct {
		claims caller.Claims
		c      Caller
		lead   any
		by     any
	}{
		{asOlivia, Caller{Person: "olivia"}, nil, "olivia"},
		{oliviasAgent, Caller{Person: "olivia", Agent: oliviasAgent.Sub, Model: oliviasAgent.AgentRev}, oliviasAgent.Sub, "olivia"},
		{planning, houseCaller, "house", nil},
	} {
		name := fmt.Sprintf("n%d", i)
		if a, err := w.add(c.claims, c.c, name, half); err != nil || !a.New {
			t.Fatalf("%s adds an item: %+v, %v", c.c, a, err)
		}
		if task := w.get("tasks/" + name); task["lead"] != c.lead || task["by"] != c.by {
			t.Errorf("%s's task names the lead %v and who added it %v, want %v and %v", c.c, task["lead"], task["by"], c.lead, c.by)
		}
	}
	const only = " can't add to problem p1: its owner adds tasks, and so do its product owners, its house agents, and those people's own agents that have the problems:plan scope"
	for _, c := range []struct {
		name   string
		claims caller.Claims
		c      Caller
		want   string
	}{
		{"a member", asAlice, alice, "alice" + only},
		{"a member's agent", alicesDesk, alicesDeskCaller, only},
		{"the owner's agent without the scope", caller.Claims{Sub: "cc", Kind: "agent", AgentRev: "cc-1", ActOnBehalf: "olivia", Scope: "desk"},
			Caller{Person: "olivia", Agent: "cc"}, only},
		{"a house agent without the scope", house, houseCaller, "house agent house" + only},
		{"a stranger", caller.Claims{Sub: "eve"}, Caller{Person: "eve"}, "eve" + only},
	} {
		if a, err := w.add(c.claims, c.c, "", half); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), c.want) || a != (Added{}) {
			t.Errorf("%s: %+v, %v, want an error saying %q", c.name, a, err, c.want)
		}
	}
	if _, err := w.desk.Add(context.Background(), as(w.url, asOlivia), Caller{Person: "olivia"}, "none", "", half); err == nil || err.Error() != NoProblem("none").Error() {
		t.Errorf("a problem that isn't there: %v", err)
	}
	w.waitFor(w.desk.Data, "tasks", "problem", "p1", 6)
}

// The projection can be behind the log: a call sent again because its answer
// was lost finds the task it added.
func TestAddBehindTheLog(t *testing.T) {
	w := newWorld(t)
	asks := Caller{Person: "olivia"}
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{}, queries: map[string][]byte{}, hidden: map[string]bool{}, api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	w.desk.Data = as(srv.URL, deskClaims)
	first, err := w.add(asOlivia, asks, "", half)
	if err != nil || !first.New {
		t.Fatalf("added %+v, %v", first, err)
	}
	lag.gets["tasks/"+first.Task] = nil
	if again, err := w.add(asOlivia, asks, "", half); err != nil || again.New || again.Task != first.Task || lag.served != 1 {
		t.Errorf("again, with the task not showing yet: %+v, %v, after %d old answers", again, err, lag.served)
	}
	late := &lateTask{path: "/v1/documents/tasks/" + first.Task}
	w.desk.Data.HTTP = &http.Client{Transport: late}
	if other, err := w.add(asOlivia, asks, "", problems.Item{Title: half.Title, Wants: "It is quick, too."}); err != nil || !other.New || other.Task != first.Task+"-2" || late.missed == 0 {
		t.Errorf("other words, with the task showing late: %+v, %v, after %d reads missed it", other, err, late.missed)
	}
}

// A read or a write the Data API can't serve is an error, not a guess.
func TestAddWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	asks := Caller{Person: "olivia"}
	reads := func(path string) func(*http.Request, []byte) bool {
		return func(r *http.Request, _ []byte) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, path)
		}
	}
	for _, c := range []struct {
		name        string
		desk, asked func(*http.Request, []byte) bool
	}{
		{"the problem", reads("problems/p1"), nil},
		{"the task", reads("tasks/double-a-number"), nil},
		{"adding it", nil, func(r *http.Request, body []byte) bool {
			return r.URL.Path == "/v1/batch" && bytes.Contains(body, []byte(`"path":"tasks/`))
		}},
	} {
		cl := as(w.url, asOlivia)
		cl.HTTP = &http.Client{Transport: &tap{refuse: c.asked}}
		a, err := w.through(&tap{refuse: c.desk}).Add(context.Background(), cl, asks, "p1", "", half)
		if status(err) != http.StatusServiceUnavailable || a != (Added{}) {
			t.Errorf("%s: %+v, %v", c.name, a, err)
		}
	}
	w.waitFor(w.desk.Data, "tasks", "problem", "p1", 3)
}

// The tool as people and agents see it: who may add is told before they try,
// and whoever may not reads what to do instead.
func TestMCPAdd(t *testing.T) {
	w := newWorld(t)
	endpoint := w.mcpURL()
	in := map[string]any{"problem": "p1", "title": " " + half.Title + "\n", "wants": strings.ReplaceAll(half.Wants, "\n", "\r\n") + "\n"}
	may := func(c *caller.Claims) string {
		t.Helper()
		var o ProblemsOut
		must(t, connect(t, endpoint, c), ToolProblems, struct{}{}, &o)
		var ids []string
		for _, p := range o.Problems {
			if p.CanAdd {
				ids = append(ids, p.ID)
			}
		}
		return strings.Join(ids, " ")
	}
	noPlan := oliviasAgent
	noPlan.Scope = "desk"
	guest := (*caller.Claims)(nil)
	for _, c := range []struct {
		name  string
		who   *caller.Claims
		may   string
		wants string // what the refusal says, if it is one
	}{
		{"olivia", &asOlivia, "p1 pub", ""},
		{"her agent that may plan", &oliviasAgent, "p1 pub", ""},
		{"a house agent that may plan", &planning, "p1 pub", ""},
		{"her agent that may not", &noPlan, "", "agent client:claude-code:olivia needs the problems:plan scope to add to a problem. Tell your person what it needs instead"},
		{"alice", &asAlice, "", "alice can't add to problem p1: its owner adds tasks"},
		{"a guest", guest, "", "sign in"},
		{"a service", &checkerClaims, "", "a workload caller adds nothing to a problem"},
	} {
		if got := may(c.who); got != c.may {
			t.Errorf("%s may add to %q, want %q", c.name, got, c.may)
		}
		cs := connect(t, endpoint, c.who)
		if c.wants != "" {
			refused(t, cs, ToolAdd, in, c.wants)
			continue
		}
		var a Added
		must(t, cs, ToolAdd, in, &a)
		if a.Task != "double-a-number" || a.Title != half.Title || a.New != (c.name == "olivia") {
			t.Errorf("%s added %+v", c.name, a)
		}
	}
	if task := w.get("tasks/double-a-number"); task["wants"] != half.Wants || task["title"] != half.Title {
		t.Errorf("the task is %v", task)
	}
	cs := connect(t, endpoint, &asOlivia)
	refused(t, cs, ToolAdd, map[string]any{"problem": "p1", "title": "Only this", "wants": " "}, "it is only a title: say what should be true once it is done")
	refused(t, cs, ToolAdd, map[string]any{"problem": "p1", "title": "", "wants": "This."}, "it has no title")
	var a Added
	must(t, cs, ToolAdd, map[string]any{"problem": "p1", "title": "Mine", "wants": "This.", "task": "my-own"}, &a)
	if a != (Added{Problem: "p1", Task: "my-own", Title: "Mine", New: true}) {
		t.Errorf("with a name: %+v", a)
	}

	// Whoever takes the map from the board reads the words with the task.
	var raw struct {
		Tasks []map[string]any `json:"tasks"`
	}
	must(t, cs, ToolStatus, map[string]any{"problem": "p1"}, &raw)
	n := 0
	for _, ts := range raw.Tasks {
		if wants, ok := ts["wants"]; ok {
			n++
			if ts["task"] == "double-a-number" && wants != half.Wants {
				t.Errorf("the board says %q", wants)
			}
		}
	}
	if n != 2 {
		b, _ := json.Marshal(raw)
		t.Errorf("%d tasks have words on the board, want 2: %s", n, b)
	}
}

// Adding wakes whoever waits for the problem to move.
func TestAddMovesTheBoard(t *testing.T) {
	w := newWorld(t)
	moved := make(chan string, 8)
	w.desk.Moved = func(problem string) { moved <- problem }
	if _, err := w.add(asOlivia, Caller{Person: "olivia"}, "", half); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-moved:
		if p != "p1" {
			t.Errorf("problem %s moved", p)
		}
	case <-time.After(10 * time.Second):
		t.Error("the board wasn't told")
	}
}
