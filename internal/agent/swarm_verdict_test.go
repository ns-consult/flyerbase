package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// A task whose brief names a shared problem's task needs a hand-in in its
// result, and the verifier can mark it verified only once the checker's
// newest verdict on that hand-in passed. Rejecting needs no verdict.
func TestSwarmVerifyNeedsPlatformVerdict(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner", MaxTasks: 3, MaxRounds: 2},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask, MaxAttempts: 1},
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
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any, error) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := tools[name].Run(ctx, env, "call-"+name+in, json.RawMessage(in))
			b, _ := json.Marshal(out)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if ok(m, err) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %v %v", name, in, m, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	refused := func(sub string) func(map[string]any, error) bool {
		return func(_ map[string]any, err error) bool { return err != nil && strings.Contains(err.Error(), sub) }
	}
	is := func(k string, val any) func(map[string]any, error) bool {
		return func(r map[string]any, err error) bool { return err == nil && r[k] == val }
	}
	write := func(method, path string, doc map[string]any) {
		t.Helper()
		if err := wEnv.data().do(ctx, method, "/v1/documents/"+path, doc, nil); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}

	write(http.MethodPost, "boards/run-g1", map[string]any{"topic": "fix the flaky test", "role": v1alpha1.RoleLead, "status": BoardOpen, "author": "ops", "run": "g1"})
	want(lead, leadEnv, ToolSwarmClaim, `{"id":"run-g1"}`, is("claimed", true))
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-g1","tasks":[{"role":"work","objective":"x","check":{"problem":"p1","task":"a/b"}}]}`,
		refused(`check names problem "p1" and task "a/b"`))
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-g1","tasks":[
		{"id":"a","role":"work","objective":"fix the parser","check":{"problem":"p1","task":"t1"}},
		{"id":"b","role":"work","objective":"fix the printer","check":{"problem":"p1","task":"t2"}}]}`,
		func(r map[string]any, err error) bool { return err == nil && len(r["planned"].([]any)) == 2 })

	// The result has to name the hand-in.
	want(w, wEnv, ToolSwarmClaim, `{"id":"a"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{"summary":"done"}}`, refused("put the hand-in's id in the result as handin"))
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{"handin":"../h1"}}`, refused("as handin"))
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{"handin":"h1"}}`, is("completed", true))

	verify := `{"id":"a","verdict":"verified","findings":"the parser handles the new cases"}`
	want(v, vEnv, ToolSwarmVerify, verify, refused("names hand-in h1, which doesn't exist"))
	write(http.MethodPost, "handins/h1", map[string]any{"problem": "p9", "task": "t1"})
	want(v, vEnv, ToolSwarmVerify, verify, refused("which is for problem p9 task t1, not problem p1 task t1"))
	write(http.MethodPatch, "handins/h1?updateMask=problem", map[string]any{"problem": "p1"})
	want(v, vEnv, ToolSwarmVerify, verify, refused("hand-in h1 has no platform verdict yet"))
	// A verdict on another task, or another problem, doesn't count, even
	// a newer one.
	write(http.MethodPost, "verdicts/v0", map[string]any{"problem": "p1", "task": "t2", "handin": "h1", "outcome": "pass", "createdAt": "2026-12-23T11:00:00Z"})
	write(http.MethodPost, "verdicts/v0b", map[string]any{"problem": "p9", "task": "t1", "handin": "h1", "outcome": "pass", "createdAt": "2026-12-23T11:00:00Z"})
	write(http.MethodPost, "verdicts/v1", map[string]any{"problem": "p1", "task": "t1", "handin": "h1", "outcome": "fail", "createdAt": "2026-12-23T10:00:00Z"})
	want(v, vEnv, ToolSwarmVerify, verify, refused("the platform's verdict on hand-in h1 is fail"))
	// An older pass doesn't outweigh the newest fail; a newer pass does.
	write(http.MethodPost, "verdicts/v2", map[string]any{"problem": "p1", "task": "t1", "handin": "h1", "outcome": "pass", "createdAt": "2026-12-23T09:30:00Z"})
	want(v, vEnv, ToolSwarmVerify, verify, refused("is fail"))
	write(http.MethodPost, "verdicts/v3", map[string]any{"problem": "p1", "task": "t1", "handin": "h1", "outcome": "pass", "createdAt": "2026-12-23T10:05:00Z"})
	want(v, vEnv, ToolSwarmVerify, verify, is("recorded", true))

	// Rejecting needs no verdict: the verifier may refuse what the
	// platform hasn't judged.
	want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"b","result":{"handin":"h2"}}`, is("completed", true))
	want(v, vEnv, ToolSwarmVerify, `{"id":"b","verdict":"rejected","findings":"the printer still drops the last line"}`, is("recorded", true))

	var goal struct{ Data map[string]any }
	if err := leadEnv.data().do(ctx, http.MethodGet, "/v1/documents/boards/a", nil, &goal); err != nil || goal.Data["status"] != BoardVerified {
		t.Fatalf("task a: %v %v", goal.Data["status"], err)
	}
	if br, _ := goal.Data["brief"].(map[string]any); fmt.Sprint(br["check"]) != "map[problem:p1 task:t1]" {
		t.Errorf("task a's brief %v", br)
	}
}
