package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// A member's model calls while it holds a task are tagged with the task;
// once the task's cap refuses a call, the runtime releases the task as
// too_big with what it spent and ends the session (issue #351).
func TestTaskCapReleasesTheTask(t *testing.T) {
	rt, sc, _ := setup(t, nil)
	gw := rt.Model.(direct).g
	rt.Swarm = &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "writer", Roles: []string{"work"}}},
		Budget:  v1alpha1.SwarmBudget{TaskTokens: 40},
	}}
	gw.Swarms = []*v1alpha1.Swarm{rt.Swarm}
	var released map[string]any
	var releasedTokens int
	rt.Tools = []Tool{
		{Def: modelgw.Tool{Name: toolName(ToolSwarmClaim)}, Run: func(context.Context, Env, string, json.RawMessage) (any, error) {
			return map[string]any{"claimed": true, "id": "t1", "role": "work", "attempt": 2, "maxTokens": 100}, nil
		}},
		{Def: modelgw.Tool{Name: "work"}, Run: func(context.Context, Env, string, json.RawMessage) (any, error) {
			return "still going", nil
		}},
		{Def: modelgw.Tool{Name: toolName(ToolSwarmRelease)}, Run: func(_ context.Context, env Env, _ string, in json.RawMessage) (any, error) {
			_ = json.Unmarshal(in, &released)
			releasedTokens = env.Task.Tokens
			return map[string]any{"released": true}, nil
		}},
	}
	sc.Reply = func(r modelgw.Request) (modelgw.Response, error) {
		name := "work"
		if len(r.Messages) == 1 {
			name = toolName(ToolSwarmClaim)
		}
		return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 20, OutputTokens: 5},
			Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: "c" + string(rune('0'+len(r.Messages))), Name: name, Input: json.RawMessage(`{"id":"t1"}`)}}}, nil
	}
	ended, err := rt.Handle(context.Background(), trigger(t, 0))
	if err != nil || ended.Outcome != Budget || !strings.Contains(ended.Reason, "release it with swarm.release") {
		t.Fatalf("%+v %v", ended, err)
	}
	if sc.Calls[0].Task != nil {
		t.Fatalf("the call before the claim was tagged: %+v", sc.Calls[0].Task)
	}
	if got := sc.Calls[1].Task; got == nil || *got != (modelgw.TaskRef{Swarm: "fix", ID: "t1", Attempt: 2, MaxTokens: 100}) {
		t.Fatalf("held task call tagged %+v", got)
	}
	// 25 spent, 15 left: the answer is held to what the task has left.
	if len(sc.Calls) != 3 || sc.Calls[2].MaxTokens != 15 {
		t.Fatalf("%d calls, last max tokens %d", len(sc.Calls), sc.Calls[len(sc.Calls)-1].MaxTokens)
	}
	if released["id"] != "t1" || released["reason"] != "too_big" || releasedTokens != 50 {
		t.Fatalf("released %v with %d tokens", released, releasedTokens)
	}
}

func TestHeldTaskFromSteps(t *testing.T) {
	rt := &Runtime{Swarm: &v1alpha1.Swarm{}}
	use := func(id, name, in string) modelgw.Part {
		return modelgw.Part{Type: modelgw.ToolUse, ID: id, Name: toolName(name), Input: json.RawMessage(in)}
	}
	res := func(id, out string, isErr bool) modelgw.Part {
		return modelgw.Part{Type: modelgw.ToolResult, ID: id, Text: out, IsError: isErr}
	}
	claim := Step{Content: []modelgw.Part{use("1", ToolSwarmClaim, `{"id":"a"}`)},
		Results: []modelgw.Part{res("1", `{"claimed":true,"id":"a","role":"work","attempt":1}`, false)}}
	spend := Step{Task: &StepTask{ID: "a", Attempt: 1, Tokens: 70}}
	if h := rt.heldTask([]Step{claim, spend}); h == nil || h.ID != "a" || h.Tokens != 70 {
		t.Fatalf("held %+v", h)
	}
	failedDone := Step{Content: []modelgw.Part{use("2", ToolSwarmComplete, `{"id":"a"}`)}, Results: []modelgw.Part{res("2", "no", true)}}
	if h := rt.heldTask([]Step{claim, failedDone}); h == nil {
		t.Fatal("a failed complete let go of the task")
	}
	done := Step{Content: []modelgw.Part{use("3", ToolSwarmComplete, `{"id":"a"}`)}, Results: []modelgw.Part{res("3", `{"completed":true}`, false)}}
	if h := rt.heldTask([]Step{claim, done}); h != nil {
		t.Fatalf("still held after complete: %+v", h)
	}
	lost := Step{Content: []modelgw.Part{use("4", ToolSwarmClaim, `{"id":"b"}`)}, Results: []modelgw.Part{res("4", `{"claimed":false}`, false)}}
	if h := rt.heldTask([]Step{claim, lost}); h == nil || h.ID != "a" {
		t.Fatalf("a lost claim moved the task: %+v", h)
	}
	goal := Step{Content: []modelgw.Part{use("5", ToolSwarmClaim, `{"id":"g"}`)}, Results: []modelgw.Part{res("5", `{"claimed":true,"id":"g","role":"lead"}`, false)}}
	if h := rt.heldTask([]Step{goal}); h != nil {
		t.Fatalf("a lead's goal is a held task: %+v", h)
	}
	if h := (&Runtime{}).heldTask([]Step{claim}); h != nil {
		t.Fatal("held a task outside a swarm")
	}
}

// The board side of task caps: a brief carries maxTokens, a claim tells
// the worker its attempt and cap, and complete, release and a rejection
// keep what each attempt spent.
func TestBoardRecordsTaskSpend(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Budget:  v1alpha1.SwarmBudget{TaskTokens: 5000},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner"},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask, MaxAttempts: 3},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	trigger, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	member := func(agent string) (Custom, Env) {
		tools, err := SwarmTools(sw, agent, nil)
		if err != nil {
			t.Fatal(err)
		}
		return tools, Env{DataURL: url, Creds: agentClaims(agent), Session: &Session{ID: "s-" + agent, Trigger: trigger}}
	}
	lead, leadEnv := member("planner")
	w, wEnv := member("w")
	v, vEnv := member("v")
	// want retries while reads trail the log.
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any) bool) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := tools[name].Run(ctx, env, "call-"+name+in, json.RawMessage(in))
			b, _ := json.Marshal(out)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if err == nil && ok(m) {
				return m
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %v %v", name, in, m, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	is := func(k string, val any) func(map[string]any) bool {
		return func(m map[string]any) bool { return m[k] == val }
	}
	// doc reads a task once it has settled into status.
	doc := func(id, status string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, d, _, err := board{sw: sw}.task(ctx, wEnv, id)
			if err == nil && d["status"] == status {
				return d
			}
			if time.Now().After(deadline) {
				t.Fatalf("task %s: %v %v", id, d, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	if err := leadEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/run-g1",
		map[string]any{"topic": "goal", "role": v1alpha1.RoleLead, "status": BoardOpen, "author": "ops", "run": "g1"}, nil); err != nil {
		t.Fatal(err)
	}
	want(lead, leadEnv, ToolSwarmClaim, `{"id":"run-g1"}`, is("claimed", true))
	if _, err := lead[ToolSwarmPlan].Run(ctx, leadEnv, "p0", json.RawMessage(`{"goal":"run-g1","tasks":[{"id":"x","role":"work","objective":"o","maxTokens":-1}]}`)); err == nil {
		t.Fatal("planned a negative cap")
	}
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-g1","tasks":[{"id":"a","role":"work","objective":"fix it","maxTokens":2000},{"id":"b","role":"work","objective":"other"}]}`,
		func(m map[string]any) bool { return m["planned"] != nil })

	c := want(w, wEnv, ToolSwarmClaim, `{"id":"a"}`, is("claimed", true))
	if c["attempt"] != float64(1) || c["maxTokens"] != float64(2000) || c["tokenCap"] != float64(2000) {
		t.Fatalf("claim %v", c)
	}
	wEnv.Task = &HeldTask{ID: "a", Attempt: 1, Tokens: 1234}
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{}}`, is("completed", true))
	if d := doc("a", BoardDone); d["tokens"] != float64(1234) {
		t.Fatalf("done task tokens %v", d["tokens"])
	}
	want(v, vEnv, ToolSwarmVerify, `{"id":"a","verdict":"rejected","findings":"no"}`, is("reopened", true))
	if d := doc("a", BoardOpen); d["tokens"] != nil || num(anyList(d["attempts"])[0].(map[string]any)["tokens"]) != 1234 {
		t.Fatalf("reopened task %v", d)
	}
	if c := want(w, wEnv, ToolSwarmClaim, `{"id":"a"}`, is("claimed", true)); c["attempt"] != float64(2) {
		t.Fatalf("second claim %v", c)
	}
	wEnv.Task = &HeldTask{ID: "a", Attempt: 2, Tokens: 2000}
	want(w, wEnv, ToolSwarmRelease, `{"id":"a","reason":"too_big","details":"cap"}`, is("released", true))
	if d := doc("a", BoardReleased); d["tokens"] != float64(2000) {
		t.Fatalf("released task tokens %v", d["tokens"])
	}
	// Without a brief cap the swarm's applies.
	if c := want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, is("claimed", true)); c["tokenCap"] != float64(5000) || c["maxTokens"] != nil {
		t.Fatalf("claim b %v", c)
	}
}
