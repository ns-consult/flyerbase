package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// agentClaims sends the agent's identity as the unverified payload header
// the test Data API trusts.
type agentClaims string

func (a agentClaims) Apply(r *http.Request) {
	b, _ := json.Marshal(caller.Claims{Sub: string(a), Kind: "agent", AgentRev: string(a) + "-test"})
	r.Header.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
}

func boardAPI(t *testing.T) string {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	rs, err := rules.LoadDir("testdata/swarm-rules")
	if err != nil {
		t.Fatal(err)
	}
	api := &dataapi.API{Log: l, Store: st, Rules: rules.New(rs), Types: map[string]string{"boards": "Board"},
		Source: "//flyerbase/projects/demo/envs/dev/databases/default", TrustPayloadHeader: true}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

// Members claim board tasks by conditional write: of members racing for a
// task exactly one wins, a lease that ran out frees it, and only the
// claimer completes it.
func TestSwarmBoard(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "triage"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "lead"}, {Agent: "a", Roles: []string{"check"}}, {Agent: "b", Roles: []string{"check"}}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "check", Lease: "1m"}},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	trigger, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	member := func(agent string) (Custom, Env) {
		tools, err := SwarmTools(sw, agent, clock)
		if err != nil {
			t.Fatal(err)
		}
		return tools, Env{DataURL: url, Creds: agentClaims(agent), Session: &Session{ID: "s-" + agent, Trigger: trigger}}
	}
	run := func(tools Custom, env Env, name, in string) map[string]any {
		t.Helper()
		out, err := tools[name].Run(ctx, env, "call-"+name, json.RawMessage(in))
		if err != nil {
			t.Fatalf("%s %s: %v", name, in, err)
		}
		b, _ := json.Marshal(out)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}
	lead, leadEnv := member("lead")
	ta, envA := member("a")
	tb, envB := member("b")

	if _, err := SwarmTools(sw, "stranger", nil); err == nil {
		t.Fatal("tools for a non-member")
	}
	if _, err := lead[ToolSwarmPost].Run(ctx, leadEnv, "c0", json.RawMessage(`{"topic":"x","role":"cook","data":{}}`)); err == nil {
		t.Fatal("posted a task for an undeclared role")
	}
	run(lead, leadEnv, ToolSwarmPost, `{"id":"t1","topic":"check flyer 7","role":"check","data":{"flyer":"7"}}`)
	run(lead, leadEnv, ToolSwarmPost, `{"id":"n1","topic":"fyi","data":{"note":"venue changed"}}`)

	// a and b race for t1: exactly one wins.
	var wg sync.WaitGroup
	results := make([]map[string]any, 2)
	for i, m := range []struct {
		tools Custom
		env   Env
	}{{ta, envA}, {tb, envB}} {
		wg.Go(func() { results[i] = run(m.tools, m.env, ToolSwarmClaim, `{"id":"t1"}`) })
	}
	wg.Wait()
	won := 0
	winner, loser := ta, tb
	winnerEnv, loserEnv := envA, envB
	for i, r := range results {
		if r["claimed"] == true {
			won++
			if i == 1 {
				winner, loser, winnerEnv, loserEnv = tb, ta, envB, envA
			}
		}
	}
	if won != 1 {
		t.Fatalf("%d members won the claim: %v", won, results)
	}

	// The loser is told it is taken, and may not complete it.
	if r := run(loser, loserEnv, ToolSwarmClaim, `{"id":"t1"}`); r["claimed"] != false || !strings.Contains(r["reason"].(string), "claimed by") {
		t.Fatalf("second claim: %v", r)
	}
	if _, err := loser[ToolSwarmComplete].Run(ctx, loserEnv, "c1", json.RawMessage(`{"id":"t1","result":{}}`)); err == nil {
		t.Fatal("completed a task claimed by another member")
	}
	// Notes are not tasks; the lead has no role to claim with.
	if _, err := winner[ToolSwarmClaim].Run(ctx, winnerEnv, "c2", json.RawMessage(`{"id":"n1"}`)); err == nil || !strings.Contains(err.Error(), "not a task") {
		t.Fatalf("claimed a note: %v", err)
	}

	// The winner's lease runs out: the other member takes the task over.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	if r := run(loser, loserEnv, ToolSwarmClaim, `{"id":"t1"}`); r["claimed"] != true {
		t.Fatalf("claim after lease: %v", r)
	}
	if _, err := winner[ToolSwarmComplete].Run(ctx, winnerEnv, "c3", json.RawMessage(`{"id":"t1","result":{}}`)); err == nil {
		t.Fatal("completed after losing the lease")
	}
	if r := run(loser, loserEnv, ToolSwarmComplete, `{"id":"t1","result":{"ok":true}}`); r["completed"] != true {
		t.Fatalf("complete: %v", r)
	}
	// Reads may trail the log a little; a stale read only ever refuses.
	deadline := time.Now().Add(5 * time.Second)
	for {
		r := run(winner, winnerEnv, ToolSwarmClaim, `{"id":"t1"}`)
		if r["claimed"] != false {
			t.Fatalf("claim of a done task: %v", r)
		}
		if r["reason"] == "task is done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never saw the task done: %v", r)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A lead plans a goal into typed tasks within its caps; a task waits for
// the tasks it depends on; a result must match its brief's output schema;
// with verify per task required, only verified tasks count; the verifier
// records verdicts and the lead completes the goal once every task is
// finished.
func TestSwarmLeadAndVerifier(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner", MaxTasks: 2, MaxRounds: 1},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask, Required: true, MaxAttempts: 2},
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
	if _, ok := w[ToolSwarmPlan]; ok {
		t.Fatal("a worker got swarm.plan")
	}
	if _, ok := lead[ToolSwarmVerify]; ok {
		t.Fatal("the lead got swarm.verify")
	}
	call := func(tools Custom, env Env, name, in string) (map[string]any, error) {
		out, err := tools[name].Run(ctx, env, "call-"+name+in, json.RawMessage(in))
		b, _ := json.Marshal(out)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, err
	}
	// eventually retries while reads trail the log.
	eventually := func(what string, f func() (bool, string)) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			ok, last := f()
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s", what, last)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any, error) bool) {
		t.Helper()
		eventually(name+" "+in, func() (bool, string) {
			r, err := call(tools, env, name, in)
			return ok(r, err), fmt.Sprintf("%v %v", r, err)
		})
	}
	refused := func(sub string) func(map[string]any, error) bool {
		return func(_ map[string]any, err error) bool { return err != nil && strings.Contains(err.Error(), sub) }
	}
	is := func(k string, v any) func(map[string]any, error) bool {
		return func(r map[string]any, err error) bool { return err == nil && r[k] == v }
	}

	// The run controller posts the goal for the lead.
	if err := leadEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/run-g1",
		map[string]any{"topic": "fix the flaky test", "role": v1alpha1.RoleLead, "status": BoardOpen, "author": "ops", "run": "g1"}, nil); err != nil {
		t.Fatal(err)
	}
	want(w, wEnv, ToolSwarmClaim, `{"id":"run-g1"}`, refused("for role lead"))
	want(lead, leadEnv, ToolSwarmClaim, `{"id":"run-g1"}`, is("claimed", true))

	plan := `{"goal":"run-g1","tasks":[
		{"id":"a","role":"work","objective":"find the cause","output":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}},
		{"id":"b","role":"work","objective":"fix it","boundaries":"only touch the test","dependsOn":["a"]}`
	want(lead, leadEnv, ToolSwarmPlan, plan+`,{"role":"work","objective":"one too many"}]}`, refused("maxTasks"))
	if _, err := call(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-g1","tasks":[{"role":"cook","objective":"x"}]}`); err == nil || !strings.Contains(err.Error(), "not one of the swarm's roles") {
		t.Fatalf("plan for an unknown role: %v", err)
	}
	want(lead, leadEnv, ToolSwarmPlan, plan+`]}`, func(r map[string]any, err error) bool { return err == nil && len(r["planned"].([]any)) == 2 })
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-g1","tasks":[{"role":"work","objective":"again"}]}`, refused("maxRounds"))

	// b waits for a; a's result must match its output schema.
	want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, func(r map[string]any, err error) bool {
		return err == nil && r["claimed"] == false && strings.Contains(fmt.Sprint(r["reason"]), "waiting for task a")
	})
	want(w, wEnv, ToolSwarmClaim, `{"id":"a"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{"n":"three"}}`, refused("output schema"))
	want(lead, leadEnv, ToolSwarmComplete, `{"id":"run-g1","result":{}}`, refused("tasks not finished"))
	want(w, wEnv, ToolSwarmComplete, `{"id":"a","result":{"n":3}}`, is("completed", true))
	// Done is not enough while verification is required.
	want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, func(r map[string]any, err error) bool {
		return err == nil && r["claimed"] == false && strings.Contains(fmt.Sprint(r["reason"]), "a, which is done")
	})
	want(v, vEnv, ToolSwarmVerify, `{"id":"run-g1","verdict":"verified","findings":"x"}`, refused("not a planned task"))
	if _, err := call(v, vEnv, ToolSwarmVerify, `{"id":"a","verdict":"verified","findings":"looks right","checks":[{"name":"go test","passed":false}]}`); err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Fatalf("verified past a failed check: %v", err)
	}
	want(v, vEnv, ToolSwarmVerify, `{"id":"a","verdict":"verified","findings":"reran it 20 times","checks":[{"name":"go test -count 20","passed":true}]}`, is("recorded", true))
	want(v, vEnv, ToolSwarmVerify, `{"id":"a","verdict":"rejected","findings":"changed my mind"}`, is("recorded", false))
	want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"b","result":{"patch":"..."}}`, is("completed", true))
	want(lead, leadEnv, ToolSwarmComplete, `{"id":"run-g1","result":{}}`, refused("b is done"))
	// The first rejection puts b back to open with the attempt kept; the
	// second, its last attempt, is final.
	want(v, vEnv, ToolSwarmVerify, `{"id":"b","verdict":"rejected","findings":"the test still fails"}`, is("reopened", true))
	want(lead, leadEnv, ToolSwarmComplete, `{"id":"run-g1","result":{}}`, refused("b is open"))
	want(w, wEnv, ToolSwarmClaim, `{"id":"b"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"b","result":{"patch":"second try"}}`, is("completed", true))
	want(v, vEnv, ToolSwarmVerify, `{"id":"b","verdict":"rejected","findings":"still fails"}`, func(r map[string]any, err error) bool {
		return err == nil && r["status"] == BoardRejected && r["reopened"] == false
	})
	want(lead, leadEnv, ToolSwarmComplete, `{"id":"run-g1","result":{"summary":"cause found; fix rejected"}}`, is("completed", true))

	// A worker hands back a task it cannot do honestly.
	if err := leadEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/c", map[string]any{"topic": "x", "role": "work", "status": BoardOpen, "author": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	want(w, wEnv, ToolSwarmClaim, `{"id":"c"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmRelease, `{"id":"c","reason":"spec_seems_wrong","details":"the test asserts on wall-clock time"}`, is("released", true))
	want(w, wEnv, ToolSwarmClaim, `{"id":"c"}`, is("reason", "task is released"))
}

// Setbacks in a row stall a goal: a rejection or a release adds one, a
// verified task resets the count, and at maxStalls the goal's open tasks
// pause until the lead's replan resumes the ones it keeps.
func TestSwarmStall(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner", MaxTasks: 7, MaxStalls: 2},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask, Required: true, MaxAttempts: 1},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	trigger, _ := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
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
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := tools[name].Run(ctx, env, "call-"+name+in, json.RawMessage(in))
			b, _ := json.Marshal(out)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if err == nil && ok(m) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %v %v", name, in, m, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	is := func(k string, v any) func(map[string]any) bool {
		return func(r map[string]any) bool { return r[k] == v }
	}
	doc := func(id string, ok func(map[string]any) bool) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var d struct{ Data map[string]any }
			err := leadEnv.data().do(ctx, http.MethodGet, "/v1/documents/boards/"+id, nil, &d)
			if err == nil && ok(d.Data) {
				return d.Data
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v %v", id, d.Data, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	stalls := func(n int) func(map[string]any) bool {
		return func(g map[string]any) bool { return num(g["stalls"]) == n }
	}

	if err := leadEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/run-s1",
		map[string]any{"topic": "fix it", "role": v1alpha1.RoleLead, "status": BoardOpen, "author": "ops", "run": "s1"}, nil); err != nil {
		t.Fatal(err)
	}
	want(lead, leadEnv, ToolSwarmClaim, `{"id":"run-s1"}`, is("claimed", true))
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-s1","tasks":[{"id":"a","role":"work","objective":"a"},{"id":"b","role":"work","objective":"b"},{"id":"c","role":"work","objective":"c"},{"id":"d","role":"work","objective":"d"},{"id":"e","role":"work","objective":"e"}]}`,
		func(r map[string]any) bool { return len(anyList(r["planned"])) == 5 })
	try := func(id string) {
		t.Helper()
		want(w, wEnv, ToolSwarmClaim, `{"id":"`+id+`"}`, is("claimed", true))
		want(w, wEnv, ToolSwarmComplete, `{"id":"`+id+`","result":{}}`, is("completed", true))
	}
	try("a")
	want(v, vEnv, ToolSwarmVerify, `{"id":"a","verdict":"rejected","findings":"wrong file"}`, is("recorded", true))
	doc("run-s1", stalls(1))
	try("b")
	want(v, vEnv, ToolSwarmVerify, `{"id":"b","verdict":"verified","findings":"ok"}`, is("recorded", true))
	doc("run-s1", stalls(0))
	want(w, wEnv, ToolSwarmClaim, `{"id":"c"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmRelease, `{"id":"c","reason":"spec_seems_wrong","details":"c contradicts b"}`, is("released", true))
	doc("run-s1", stalls(1))
	try("d")
	want(v, vEnv, ToolSwarmVerify, `{"id":"d","verdict":"rejected","findings":"breaks b"}`, is("stalled", true))

	g := doc("run-s1", func(g map[string]any) bool { return g["stalled"] == true })
	if num(g["stalls"]) != 2 || len(anyList(g["setbacks"])) < 3 {
		t.Fatalf("stalled goal = %v", g)
	}
	// d's rejection stalled the goal: its setback must see that write,
	// however far behind the projection is.
	var dSetback map[string]any
	for _, sb := range anyList(g["setbacks"]) {
		if m, _ := sb.(map[string]any); m["id"] == "d" {
			dSetback = m
		}
	}
	if dSetback == nil || dSetback["findings"] != "breaks b" {
		t.Fatalf("setbacks lack d's rejection: %v", g["setbacks"])
	}
	doc("e", is("status", BoardPaused))
	want(w, wEnv, ToolSwarmClaim, `{"id":"e"}`, is("reason", "task is paused"))
	want(lead, leadEnv, ToolSwarmComplete, `{"id":"run-s1","result":{}}`, func(r map[string]any) bool { return r["completed"] == true })

	// A second goal: the replan resumes what it keeps and cancels the rest.
	if err := leadEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/run-s2",
		map[string]any{"topic": "again", "role": v1alpha1.RoleLead, "status": BoardOpen, "author": "ops", "run": "s2"}, nil); err != nil {
		t.Fatal(err)
	}
	want(lead, leadEnv, ToolSwarmClaim, `{"id":"run-s2"}`, is("claimed", true))
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-s2","tasks":[{"id":"p","role":"work","objective":"p"},{"id":"q","role":"work","objective":"q"},{"id":"r","role":"work","objective":"r"},{"id":"s","role":"work","objective":"s"}]}`,
		func(r map[string]any) bool { return len(anyList(r["planned"])) == 4 })
	if _, err := lead[ToolSwarmPlan].Run(ctx, leadEnv, "x", json.RawMessage(`{"goal":"run-s2","resume":["r"]}`)); err == nil || !strings.Contains(err.Error(), "not stalled") {
		t.Fatalf("resume without a stall: %v", err)
	}
	for _, id := range []string{"p", "q"} {
		want(w, wEnv, ToolSwarmClaim, `{"id":"`+id+`"}`, is("claimed", true))
		want(w, wEnv, ToolSwarmRelease, `{"id":"`+id+`","reason":"too_big","details":"split it"}`, is("released", true))
	}
	doc("run-s2", func(g map[string]any) bool { return g["stalled"] == true })
	doc("s", is("status", BoardPaused))
	want(lead, leadEnv, ToolSwarmPlan, `{"goal":"run-s2","resume":["r"],"tasks":[{"id":"p2","role":"work","objective":"first half of p"}]}`,
		func(r map[string]any) bool { return len(anyList(r["planned"])) == 1 })
	doc("run-s2", func(g map[string]any) bool { return g["stalled"] == false && num(g["stalls"]) == 0 })
	doc("r", is("status", BoardOpen))
	doc("s", is("status", BoardCanceled))
}

// A heartbeat renews a claim for another lease, never past the role's
// maximum hold; a claim with no heartbeat lapses, and the member that
// takes the task over keeps the lapsed attempt on it.
func TestSwarmLeases(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "long"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "a", Roles: []string{"work"}}, {Agent: "b", Roles: []string{"work"}}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work", Lease: "1m", MaxHold: "3m"}},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := t0
	at := func(d time.Duration) { mu.Lock(); now = t0.Add(d); mu.Unlock() }
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	trigger, _ := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	member := func(agent string) (Custom, Env) {
		tools, err := SwarmTools(sw, agent, clock)
		if err != nil {
			t.Fatal(err)
		}
		return tools, Env{DataURL: url, Creds: agentClaims(agent), Session: &Session{ID: "s-" + agent, Trigger: trigger}}
	}
	ta, envA := member("a")
	tb, envB := member("b")
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any, error) bool) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := tools[name].Run(ctx, env, "call-"+name+in, json.RawMessage(in))
			b, _ := json.Marshal(out)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if ok(m, err) {
				return m
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %v %v", name, in, m, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	is := func(k string, v any) func(map[string]any, error) bool {
		return func(r map[string]any, err error) bool { return err == nil && r[k] == v }
	}
	refused := func(sub string) func(map[string]any, error) bool {
		return func(_ map[string]any, err error) bool { return err != nil && strings.Contains(err.Error(), sub) }
	}
	exp := func(d time.Duration) func(map[string]any, error) bool {
		return is("expiresAt", t0.Add(d).Format(time.RFC3339))
	}

	if err := envA.data().do(ctx, http.MethodPost, "/v1/documents/boards/t1", map[string]any{"topic": "long job", "role": "work", "status": BoardOpen, "author": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	want(ta, envA, ToolSwarmClaim, `{"id":"t1"}`, exp(time.Minute))
	at(50 * time.Second)
	want(ta, envA, ToolSwarmHeartbeat, `{"id":"t1"}`, exp(110*time.Second))
	want(tb, envB, ToolSwarmHeartbeat, `{"id":"t1"}`, refused("not claimed by you"))
	at(100 * time.Second)
	want(tb, envB, ToolSwarmClaim, `{"id":"t1"}`, is("claimed", false))
	want(ta, envA, ToolSwarmHeartbeat, `{"id":"t1"}`, exp(160*time.Second))
	at(150 * time.Second)
	// The maximum hold caps the lease: 3m from the claim, not 1m from now.
	want(ta, envA, ToolSwarmHeartbeat, `{"id":"t1"}`, func(r map[string]any, err error) bool {
		return err == nil && r["expiresAt"] == t0.Add(3*time.Minute).Format(time.RFC3339) && r["holdEndsAt"] == r["expiresAt"]
	})
	at(3 * time.Minute)
	want(ta, envA, ToolSwarmHeartbeat, `{"id":"t1"}`, refused("maximum of 3m0s"))
	want(ta, envA, ToolSwarmComplete, `{"id":"t1","result":{}}`, refused("lapsed"))

	// b takes it over; a's attempt stays on the task.
	want(tb, envB, ToolSwarmClaim, `{"id":"t1"}`, is("claimed", true))
	var d struct{ Data map[string]any }
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = envA.data().do(ctx, http.MethodGet, "/v1/documents/boards/t1", nil, &d)
		if c, _ := d.Data["claim"].(map[string]any); c != nil && c["agent"] == "b" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("t1 = %v", d.Data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	tries := anyList(d.Data["attempts"])
	if len(tries) != 1 || !strings.Contains(fmt.Sprint(tries[0]), "maximum of 3m0s") || !strings.Contains(fmt.Sprint(tries[0]), "agent:a") {
		t.Fatalf("attempts = %v", tries)
	}
	// Without a heartbeat b's claim lapses after one lease.
	if lapsed, why := Lapsed(sw, d.Data, t0.Add(4*time.Minute)); !lapsed || why != "no heartbeat within the lease" {
		t.Fatalf("lapsed = %v %q", lapsed, why)
	}
	if lapsed, _ := Lapsed(sw, d.Data, t0.Add(3*time.Minute+30*time.Second)); lapsed {
		t.Fatal("lapsed inside the lease")
	}
}

// Independence goes by person: a verifier acting for the person a worker
// acted for can't verify that work, but another person's verifier can.
func TestSwarmVerifyByPerson(t *testing.T) {
	url := boardAPI(t)
	ctx := context.Background()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "desk"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner"},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Per: v1alpha1.VerifyTask},
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	trigger, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	member := func(agent, person string) (Custom, Env) {
		tools, err := SwarmTools(sw, agent, nil)
		if err != nil {
			t.Fatal(err)
		}
		return tools, Env{DataURL: url, Creds: agentClaims(agent), Person: person, Session: &Session{ID: "s-" + agent + person, Trigger: trigger}}
	}
	w, wEnv := member("w", "ann")
	v, annV := member("v", "ann")
	_, bobV := member("v", "bob")
	call := func(tools Custom, env Env, name, in string) (map[string]any, error) {
		out, err := tools[name].Run(ctx, env, "call-"+name+in+env.Person, json.RawMessage(in))
		b, _ := json.Marshal(out)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, err
	}
	want := func(tools Custom, env Env, name, in string, ok func(map[string]any, error) bool) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			r, err := call(tools, env, name, in)
			if ok(r, err) {
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %v %v", name, in, r, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	is := func(k string, val any) func(map[string]any, error) bool {
		return func(r map[string]any, err error) bool { return err == nil && r[k] == val }
	}
	if err := wEnv.data().do(ctx, http.MethodPost, "/v1/documents/boards/t1",
		map[string]any{"topic": "x", "role": "work", "status": BoardOpen, "author": "ops", "parent": "run-g1"}, nil); err != nil {
		t.Fatal(err)
	}
	want(w, wEnv, ToolSwarmClaim, `{"id":"t1"}`, is("claimed", true))
	want(w, wEnv, ToolSwarmComplete, `{"id":"t1","result":{"patch":"..."}}`, is("completed", true))
	want(v, annV, ToolSwarmVerify, `{"id":"t1","verdict":"verified","findings":"mine"}`, func(_ map[string]any, err error) bool {
		return err != nil && strings.Contains(err.Error(), "whom you act for")
	})
	want(v, bobV, ToolSwarmVerify, `{"id":"t1","verdict":"verified","findings":"ok"}`, is("recorded", true))

	var doc struct {
		Data struct {
			Claim        map[string]any `json:"claim"`
			Verification map[string]any `json:"verification"`
		} `json:"data"`
	}
	// Reads may trail the log: read until the verdict shows.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := wEnv.data().do(ctx, http.MethodGet, "/v1/documents/boards/t1", nil, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Data.Verification != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if doc.Data.Claim["onBehalfOf"] != "ann" || doc.Data.Verification["onBehalfOf"] != "bob" {
		t.Fatalf("claim %v, verification %v", doc.Data.Claim, doc.Data.Verification)
	}
}
