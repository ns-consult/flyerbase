package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// direct calls a Gateway in process, as the agent.
type direct struct {
	g    *modelgw.Gateway
	fail func() error
}

func (d direct) Complete(ctx context.Context, _ Credentials, r modelgw.Request) (modelgw.Response, error) {
	if d.fail != nil {
		if err := d.fail(); err != nil {
			return modelgw.Response{}, err
		}
	}
	res, err := d.g.Complete(ctx, caller.Principal{AuthType: event.AuthAgent, ID: "writer"}, r)
	if errors.Is(err, modelgw.ErrTaskBudget) {
		return res, &APIError{Status: http.StatusPaymentRequired, Msg: err.Error(), Scope: "task"}
	}
	if errors.Is(err, modelgw.ErrBudget) {
		return res, &APIError{Status: http.StatusPaymentRequired, Msg: err.Error()}
	}
	return res, err
}

type static struct{}

func (static) For(context.Context, *event.Event, bool) (Credentials, error) {
	return Bearer("tok"), nil
}

type recorded struct {
	Method, Path, Auth, Cause, Hops string
	Body                            map[string]any
}

func fakeData(t *testing.T) (*httptest.Server, func() []recorded) {
	var mu sync.Mutex
	var got []recorded
	seen := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		got = append(got, recorded{r.Method, r.URL.Path, r.Header.Get("Authorization"),
			r.Header.Get(dataapi.HeaderCausation), r.Header.Get(dataapi.HeaderHops), body})
		dup := seen[r.URL.Path]
		seen[r.URL.Path] = true
		mu.Unlock()
		if r.Method == http.MethodPost && dup {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"exists"}`))
			return
		}
		_, _ = w.Write([]byte(`{"path":"` + r.URL.Path + `","version":1}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recorded { mu.Lock(); defer mu.Unlock(); return append([]recorded(nil), got...) }
}

func writer() *v1alpha1.Agent {
	return &v1alpha1.Agent{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: "Agent"},
		Metadata: v1alpha1.ObjectMeta{Name: "writer"},
		Spec: v1alpha1.AgentSpec{
			Model:      v1alpha1.Ref{Ref: "test"},
			Prompt:     v1alpha1.Prompt{Text: "Write a note for each event."},
			Triggers:   []v1alpha1.Trigger{{Type: event.DocumentCreated, Subject: "documents/inbox/*"}},
			Tools:      []v1alpha1.ToolGrant{{Platform: ToolDataCreate, Collections: []string{"notes"}}},
			Delegation: v1alpha1.Delegation{Mode: v1alpha1.OnBehalfOf},
		},
	}
}

// script: turn 0 creates a note, turn 1 finishes.
func script(r modelgw.Request) (modelgw.Response, error) {
	if len(r.Messages) == 1 {
		return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 10, OutputTokens: 5},
			Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: "call-1", Name: "data_create",
				Input: json.RawMessage(`{"collection":"notes","data":{"text":"hi"}}`)}}}, nil
	}
	return modelgw.Response{StopReason: modelgw.EndTurn, Usage: modelgw.Usage{InputTokens: 20, OutputTokens: 5},
		Content: []modelgw.Part{{Type: modelgw.Text, Text: "done"}}}, nil
}

func setup(t *testing.T, fail func() error) (*Runtime, *modelgw.Script, func() []recorded) {
	t.Helper()
	_, js := testenv.NATS(t)
	data, calls := fakeData(t)
	sc := &modelgw.Script{Reply: script}
	gw := &modelgw.Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"test": {Provider: "fake", Model: "fake-1"}},
		Providers: map[string]modelgw.Provider{"fake": sc},
		Budget:    &modelgw.MemoryBudget{}, DefaultBudget: 1000,
		// Usage and budget events land on the agents stream too, so the
		// stream check below covers them.
		JS: js, Project: "demo", Env: "dev", Source: "//test/models",
	}
	a := writer()
	tools, err := BuildTools(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{Agent: a, Tools: tools, Model: direct{g: gw, fail: fail}, Tokens: static{}, JS: js,
		Project: "demo", Env: "dev", Source: "//test/agents/writer", DataURL: data.URL}
	if err := rt.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, StreamConfig("demo", "dev", 1).Name, nil) })
	return rt, sc, calls
}

func trigger(t *testing.T, hops int) *event.Event {
	e, err := event.New(event.DocumentCreated, "documents/inbox/m1",
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, event.DocumentData{New: map[string]any{"text": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if hops > 0 {
		e.Hops, e.CausationID = hops, "earlier"
	}
	return e
}

func TestSessionRunsAndIsIdempotent(t *testing.T) {
	rt, sc, calls := setup(t, nil)
	ctx := context.Background()
	trg := trigger(t, 0)

	ended, err := rt.Handle(ctx, trg)
	if err != nil {
		t.Fatal(err)
	}
	if ended.Outcome != Done || ended.Turns != 2 || ended.Tokens != 40 {
		t.Fatalf("%+v", ended)
	}
	got := calls()
	if len(got) != 1 || got[0].Method != "POST" || got[0].Path != "/v1/documents/notes/"+DocID(trg.ID, "call-1") ||
		got[0].Auth != "Bearer tok" || got[0].Cause != trg.ID || got[0].Hops != "0" {
		t.Fatalf("data calls: %+v", got)
	}

	// A redelivered trigger finds the finished session and does nothing.
	again, err := rt.Handle(ctx, trg)
	if err != nil || again.Outcome != Done {
		t.Fatalf("%+v %v", again, err)
	}
	if len(sc.Calls) != 2 || len(calls()) != 1 {
		t.Fatalf("redelivery repeated work: %d model calls, %d writes", len(sc.Calls), len(calls()))
	}

	// Each step is on the session subject, caused by the trigger.
	s, err := rt.load(ctx, trg)
	if err != nil || len(s.Steps) != 2 || s.Steps[0].Results[0].IsError {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestSessionResumesAfterCrash(t *testing.T) {
	n := 0
	rt, sc, calls := setup(t, func() error {
		n++
		if n == 2 { // the provider fails on the second turn
			return errors.New("provider down")
		}
		return nil
	})
	ctx := context.Background()
	trg := trigger(t, 0)
	if _, err := rt.Handle(ctx, trg); !errors.Is(err, ErrRetry) {
		t.Fatalf("want a retryable error, got %v", err)
	}
	ended, err := rt.Handle(ctx, trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	// Turn 0 was committed and not repeated: one write, and the model saw
	// turn 0 only once.
	if len(calls()) != 1 || len(sc.Calls) != 2 {
		t.Fatalf("%d writes, %d model calls", len(calls()), len(sc.Calls))
	}
}

func TestHopLimitStopsLoops(t *testing.T) {
	rt, sc, _ := setup(t, nil)
	ended, err := rt.Handle(context.Background(), trigger(t, DefaultMaxHops))
	if err != nil || ended.Outcome != Loop {
		t.Fatalf("%+v %v", ended, err)
	}
	if len(sc.Calls) != 0 {
		t.Fatal("a looping trigger must not reach the model")
	}
}

// A swarm's maxHops lowers the member's own limit, never raises it.
func TestSwarmCapsHops(t *testing.T) {
	rt, sc, _ := setup(t, nil)
	rt.Swarm = &v1alpha1.Swarm{Spec: v1alpha1.SwarmSpec{MaxHops: 1}}
	if ended, err := rt.Handle(context.Background(), trigger(t, 1)); err != nil || ended.Outcome != Loop {
		t.Fatalf("%+v %v", ended, err)
	}
	if len(sc.Calls) != 0 {
		t.Fatal("a trigger past the swarm's hop limit reached the model")
	}
	rt.Swarm.Spec.MaxHops = 50
	if ended, err := rt.Handle(context.Background(), trigger(t, DefaultMaxHops)); err != nil || ended.Outcome != Loop {
		t.Fatalf("a swarm raised the member's limit: %+v %v", ended, err)
	}
}

func TestBudgetEndsTheSession(t *testing.T) {
	rt, _, _ := setup(t, nil)
	rt.Model.(direct).g.DefaultBudget = 10 // the first turn alone uses 15
	ended, err := rt.Handle(context.Background(), trigger(t, 0))
	if err != nil || ended.Outcome != Budget {
		t.Fatalf("%+v %v", ended, err)
	}
}

// Sessions started by events of one chain share the gateway's correlation
// budget: the runtime sends the trigger's correlation id with each call.
func TestCorrelationBudgetSpansSessions(t *testing.T) {
	rt, sc, _ := setup(t, nil)
	rt.Model.(direct).g.CorrelationBudget = 50 // one session uses 40
	ctx := context.Background()
	first := trigger(t, 0)
	if ended, err := rt.Handle(ctx, first); err != nil || ended.Outcome != Done {
		t.Fatalf("first: %+v %v", ended, err)
	}
	if sc.Calls[0].Correlation == "" || sc.Calls[0].Correlation != first.CorrelationID {
		t.Fatalf("model call correlation %q, trigger's %q", sc.Calls[0].Correlation, first.CorrelationID)
	}
	// A later event in the same chain starts a new session on what is left.
	next := trigger(t, 1)
	next.CorrelationID = first.CorrelationID
	if ended, err := rt.Handle(ctx, next); err != nil || ended.Outcome != Budget {
		t.Fatalf("same chain: %+v %v", ended, err)
	}
	if ended, err := rt.Handle(ctx, trigger(t, 0)); err != nil || ended.Outcome != Done {
		t.Fatalf("new chain: %+v %v", ended, err)
	}
}

func TestGrantsLimitTools(t *testing.T) {
	rt, _, calls := setup(t, nil)
	rt.Model.(direct).g.Providers["fake"] = &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		if len(r.Messages) == 1 {
			return modelgw.Response{StopReason: modelgw.StopTool, Content: []modelgw.Part{
				{Type: modelgw.ToolUse, ID: "c1", Name: "data_create", Input: json.RawMessage(`{"collection":"secrets","data":{}}`)},
				{Type: modelgw.ToolUse, ID: "c2", Name: "data_delete", Input: json.RawMessage(`{}`)},
			}}, nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn}, nil
	}}
	trg := trigger(t, 0)
	if _, err := rt.Handle(context.Background(), trg); err != nil {
		t.Fatal(err)
	}
	s, _ := rt.load(context.Background(), trg)
	for _, r := range s.Steps[0].Results {
		if !r.IsError {
			t.Errorf("call %s should have been refused: %s", r.ID, r.Text)
		}
	}
	if len(calls()) != 0 {
		t.Fatal("nothing outside the grant may reach the Data API")
	}
}

func TestShadowDoesNotWrite(t *testing.T) {
	rt, _, calls := setup(t, nil)
	rt.Shadow = true
	trg := trigger(t, 0)
	ended, err := rt.Handle(context.Background(), trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	if len(calls()) != 0 {
		t.Fatal("a shadow revision must not write")
	}
	s, _ := rt.load(context.Background(), trg)
	if len(s.Steps) != 2 {
		t.Fatalf("shadow steps: %d", len(s.Steps))
	}
}
