package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
