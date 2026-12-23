package modelgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestBudgetAndUsage(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "AGENTS", Subjects: []string{"fb.demo.dev.agent.>"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, "AGENTS", nil) })
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "budgets"})
	if err != nil {
		t.Fatal(err)
	}
	sc := &Script{Reply: func(Request) (Response, error) {
		return Response{StopReason: EndTurn, Usage: Usage{InputTokens: 30, OutputTokens: 10}, Content: []Part{{Type: Text, Text: "ok"}}}, nil
	}}
	g := &Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"vision": {Provider: "fake", Model: "fake-1", MaxTokens: 500}},
		Providers: map[string]Provider{"fake": sc},
		Budgets:   map[string]int{"extractor": 100}, Budget: KVBudget{KV: kv},
		JS: js, Project: "demo", Env: "dev", Source: "//test/modelgw",
	}
	agent := caller.Principal{AuthType: event.AuthAgent, ID: "extractor"}
	req := Request{Model: "vision", Session: "s1", Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}}

	if _, err := g.Complete(ctx, caller.Principal{AuthType: event.AuthUser, ID: "alice"}, req); !errors.Is(err, ErrForbidden) {
		t.Fatalf("users must not call models directly: %v", err)
	}
	if _, err := g.Complete(ctx, agent, Request{Model: "nope", Session: "s1", Messages: req.Messages}); !errors.Is(err, ErrUnknownModel) {
		t.Fatal(err)
	}
	for i, want := range []int{60, 20} {
		res, err := g.Complete(ctx, agent, req)
		if err != nil || res.BudgetRemaining != want {
			t.Fatalf("call %d: %+v %v", i, res, err)
		}
	}
	// The cap on one answer shrinks with the budget.
	if got := sc.Calls[1].MaxTokens; got != 60 {
		t.Errorf("second call max tokens %d, want 60", got)
	}
	g.Complete(ctx, agent, req) //nolint:errcheck // spends the rest
	if _, err := g.Complete(ctx, agent, req); !errors.Is(err, ErrBudget) {
		t.Fatalf("want budget exhausted, got %v", err)
	}
	// Another session has its own budget.
	other := req
	other.Session = "s2"
	if _, err := g.Complete(ctx, agent, other); err != nil {
		t.Fatal(err)
	}

	// Usage and exhaustion are events.
	cons, _ := js.OrderedConsumer(ctx, "AGENTS", jetstream.OrderedConsumerConfig{FilterSubjects: []string{subject.AgentUsage("demo", "dev", "extractor")}})
	batch, _ := cons.FetchNoWait(100)
	counts := map[string]int{}
	for m := range batch.Messages() {
		var e event.Event
		_ = json.Unmarshal(m.Data(), &e)
		counts[e.Type]++
	}
	if counts[event.ModelUsage] != 4 || counts[event.BudgetExhausted] != 1 {
		t.Fatalf("events: %v", counts)
	}
}

// Sessions caused by one event share the correlation budget, so a chain of
// agents reacting to each other cannot spend without bound.
func TestCorrelationBudget(t *testing.T) {
	ctx := context.Background()
	sc := &Script{Reply: func(Request) (Response, error) {
		return Response{StopReason: EndTurn, Usage: Usage{InputTokens: 30, OutputTokens: 10}, Content: []Part{{Type: Text, Text: "ok"}}}, nil
	}}
	g := &Gateway{
		Models: map[string]v1alpha1.ModelSpec{"vision": {Provider: "fake", Model: "fake-1"},
			"embeddings": {Provider: "hash", Model: "hash-1", Dimensions: 8}},
		Providers: map[string]Provider{"fake": sc, "hash": Hash{}},
		Budgets:   map[string]int{"extractor": 100}, CorrelationBudget: 70, Budget: &MemoryBudget{},
	}
	extractor := caller.Principal{AuthType: event.AuthAgent, ID: "extractor"}
	checker := caller.Principal{AuthType: event.AuthAgent, ID: "checker"}
	msgs := []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}
	call := func(p caller.Principal, session, corr string) (Response, error) {
		return g.Complete(ctx, p, Request{Model: "vision", Session: session, Correlation: corr, Messages: msgs})
	}

	// The tighter budget sets what is left: the chain's 30, not the session's 60.
	if res, err := call(extractor, "s1", "c1"); err != nil || res.BudgetRemaining != 30 {
		t.Fatalf("first: %+v %v", res, err)
	}
	// Another agent's session in the same chain draws on it, capped to what is left.
	if res, err := call(checker, "s2", "c1"); err != nil || res.BudgetRemaining != 0 || sc.Calls[1].MaxTokens != 30 {
		t.Fatalf("second: %+v %v (max tokens %d)", res, err, sc.Calls[1].MaxTokens)
	}
	if _, err := call(extractor, "s3", "c1"); !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "correlation c1") {
		t.Fatalf("chain over budget: %v", err)
	}
	// Another chain, and a call without a correlation, are not affected.
	if _, err := call(extractor, "s4", "c2"); err != nil {
		t.Fatal(err)
	}
	if res, err := call(extractor, "s5", ""); err != nil || res.BudgetRemaining != 60 {
		t.Fatalf("no correlation: %+v %v", res, err)
	}
	// Embeddings in a session count against the chain too.
	er := EmbedRequest{Model: "embeddings", Input: []string{strings.Repeat("word ", 200)}, Session: "s6", Correlation: "c3"}
	if _, err := g.Embed(ctx, extractor, er); err != nil {
		t.Fatal(err)
	}
	if used, _ := g.Budget.Used(ctx, "correlation/c3"); used == 0 {
		t.Error("embedding tokens were not counted on the chain")
	}
	if _, err := call(checker, "s7", "c3"); !errors.Is(err, ErrBudget) {
		t.Errorf("chain spent by embeddings: %v", err)
	}
}

// Members of a swarm share its budget per window; non-members don't draw
// on it, and a new window starts the count again.
func TestSwarmBudget(t *testing.T) {
	ctx := context.Background()
	sc := &Script{Reply: func(Request) (Response, error) {
		return Response{StopReason: EndTurn, Usage: Usage{InputTokens: 30, OutputTokens: 10}, Content: []Part{{Type: Text, Text: "ok"}}}, nil
	}}
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "triage"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "extractor"}, {Agent: "checker"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Budget:  v1alpha1.SwarmBudget{Tokens: 70, Window: "1h"},
	}}
	g := &Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"vision": {Provider: "fake", Model: "fake-1"}},
		Providers: map[string]Provider{"fake": sc},
		Budgets:   map[string]int{"extractor": 100}, DefaultBudget: 100,
		Swarms: []*v1alpha1.Swarm{sw}, Now: func() time.Time { return now }, Budget: &MemoryBudget{},
	}
	call := func(agent, session string) (Response, error) {
		p := caller.Principal{AuthType: event.AuthAgent, ID: agent}
		return g.Complete(ctx, p, Request{Model: "vision", Session: session, Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}})
	}
	if res, err := call("extractor", "s1"); err != nil || res.BudgetRemaining != 30 {
		t.Fatalf("first: %+v %v", res, err)
	}
	if _, err := call("checker", "s2"); err != nil || sc.Calls[1].MaxTokens != 30 {
		t.Fatalf("second: %v (max tokens %d)", err, sc.Calls[1].MaxTokens)
	}
	if _, err := call("checker", "s3"); !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "swarm triage") {
		t.Fatalf("swarm over budget: %v", err)
	}
	// Not a member: only its own session budget applies.
	if res, err := call("publisher", "s4"); err != nil || res.BudgetRemaining != 60 {
		t.Fatalf("non-member: %+v %v", res, err)
	}
	// The next window starts the swarm's count again.
	now = now.Add(time.Hour)
	if _, err := call("checker", "s5"); err != nil {
		t.Fatalf("next window: %v", err)
	}
}

// A swarm run's calls count on the run's own line and stop at its cap;
// once the run is over every call in it is refused (ADR-0015).
func TestSwarmRunBudgetAndStop(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "AGENTS", Subjects: []string{"fb.demo.dev.agent.>"}}); err != nil {
		t.Fatal(err)
	}
	// Every event the gateway records must match its schema.
	t.Cleanup(func() { eventtest.CheckStream(t, js, "AGENTS", nil) })
	kv, err := js.CreateOrUpdateKeyValue(ctx, RunsBucket("demo", "dev", 1))
	if err != nil {
		t.Fatal(err)
	}
	runs := KVRuns{KV: kv}
	if err := runs.Put(ctx, Run{Correlation: "goal-1", Name: "fb-demo-dev/weekly", Tokens: 70}); err != nil {
		t.Fatal(err)
	}
	sc := &Script{Reply: func(Request) (Response, error) {
		return Response{StopReason: EndTurn, Usage: Usage{InputTokens: 30, OutputTokens: 10}, Content: []Part{{Type: Text, Text: "ok"}}}, nil
	}}
	budget := &MemoryBudget{}
	g := &Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"vision": {Provider: "fake", Model: "fake-1"}},
		Providers: map[string]Provider{"fake": sc}, DefaultBudget: 1000, Budget: budget, Runs: runs,
		JS: js, Project: "demo", Env: "dev", Source: "//test/modelgw",
	}
	call := func(session, correlation string) (Response, error) {
		p := caller.Principal{AuthType: event.AuthAgent, ID: "checker"}
		return g.Complete(ctx, p, Request{Model: "vision", Session: session, Correlation: correlation,
			Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}})
	}
	if res, err := call("s1", "goal-1"); err != nil || res.BudgetRemaining != 30 {
		t.Fatalf("first: %+v %v", res, err)
	}
	if _, err := call("s2", "goal-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := call("s3", "goal-1"); !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "swarm run fb-demo-dev/weekly") {
		t.Fatalf("run over budget: %v", err)
	}
	if used, _ := budget.Used(ctx, RunKey("goal-1")); used != 80 {
		t.Fatalf("run line = %d, want 80", used)
	}
	// Outside the run nothing changes.
	if _, err := call("s4", "other"); err != nil {
		t.Fatal(err)
	}
	if err := runs.Put(ctx, Run{Correlation: "goal-2", Name: "fb-demo-dev/other", Stopped: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := call("s5", "goal-2"); !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "is over") {
		t.Fatalf("stopped run: %v", err)
	}
	all, err := runs.All(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("all = %+v %v", all, err)
	}
	// Both refusals are swarm.v1.runRefused, with their reasons.
	cons, _ := js.OrderedConsumer(ctx, "AGENTS", jetstream.OrderedConsumerConfig{FilterSubjects: []string{subject.AgentUsage("demo", "dev", "checker")}})
	batch, _ := cons.FetchNoWait(100)
	var reasons []string
	for m := range batch.Messages() {
		var e event.Event
		_ = json.Unmarshal(m.Data(), &e)
		if e.Type == event.SwarmRunRefused {
			var d struct{ Reason string }
			_ = json.Unmarshal(e.Data, &d)
			reasons = append(reasons, d.Reason)
		}
	}
	if strings.Join(reasons, ",") != "budget,stopped" {
		t.Fatalf("run refusals %v, want budget then stopped", reasons)
	}
}

// A call made for a swarm task counts on that attempt's own line, capped
// by the lower of the swarm's taskTokens and the brief's maxTokens; past
// the cap the call is refused with scope task (issue #351).
func TestTaskCap(t *testing.T) {
	ctx := context.Background()
	sc := &Script{Reply: func(Request) (Response, error) {
		return Response{StopReason: EndTurn, Usage: Usage{InputTokens: 30, OutputTokens: 10}, Content: []Part{{Type: Text, Text: "ok"}}}, nil
	}}
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "w", Roles: []string{"work"}}},
		Budget:  v1alpha1.SwarmBudget{TaskTokens: 70},
	}}
	budget := &MemoryBudget{}
	g := &Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"m": {Provider: "fake", Model: "fake-1"}},
		Providers: map[string]Provider{"fake": sc}, DefaultBudget: 1000, Budget: budget, Swarms: []*v1alpha1.Swarm{sw},
	}
	call := func(agent string, task *TaskRef) (Response, error) {
		p := caller.Principal{AuthType: event.AuthAgent, ID: agent}
		return g.Complete(ctx, p, Request{Model: "m", Session: "s-" + agent, Correlation: "goal-1", Task: task,
			Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}})
	}
	a1 := &TaskRef{Swarm: "fix", ID: "a", Attempt: 1, MaxTokens: 500} // the brief can't raise the swarm's cap
	if res, err := call("w", a1); err != nil || res.TaskTokens != 40 || res.BudgetRemaining != 30 {
		t.Fatalf("first: %+v %v", res, err)
	}
	if _, err := call("w", a1); err != nil || sc.Calls[1].MaxTokens != 30 {
		t.Fatalf("second: %v (max tokens %d)", err, sc.Calls[1].MaxTokens)
	}
	_, err := call("w", a1)
	if !errors.Is(err, ErrTaskBudget) || !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "too_big or out_of_time") {
		t.Fatalf("over the cap: %v", err)
	}
	if used, _ := budget.Used(ctx, TaskKey("goal-1", a1)); used != 80 || TaskKey("goal-1", a1) != "run/goal-1/task/fix/a/1" {
		t.Fatalf("task line %s = %d", TaskKey("goal-1", a1), used)
	}
	// Another attempt and another task have their own lines; the session goes on.
	if _, err := call("w", &TaskRef{Swarm: "fix", ID: "a", Attempt: 2}); err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if _, err := call("w", nil); err != nil {
		t.Fatalf("untagged call: %v", err)
	}
	// A brief may lower the cap.
	if _, err := call("w", &TaskRef{Swarm: "fix", ID: "b", MaxTokens: 30}); err != nil || sc.Calls[len(sc.Calls)-1].MaxTokens != 30 {
		t.Fatalf("brief cap: %v", err)
	}
	if _, err := call("w", &TaskRef{Swarm: "fix", ID: "b", MaxTokens: 30}); !errors.Is(err, ErrTaskBudget) {
		t.Fatalf("brief cap not enforced: %v", err)
	}
	if _, err := call("stranger", &TaskRef{Swarm: "fix", ID: "c"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member tagged a task: %v", err)
	}
	if _, err := call("w", &TaskRef{Swarm: "fix"}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("task without an id: %v", err)
	}

	rec := httptest.NewRecorder()
	g.failCall(rec, err)
	if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), `"scope":"task"`) {
		t.Fatalf("HTTP answer %d %s", rec.Code, rec.Body)
	}
}
