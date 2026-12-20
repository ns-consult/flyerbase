package rules

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
)

type memPub struct {
	mu  sync.Mutex
	evs []*event.Event
}

func (m *memPub) Publish(_ context.Context, _ string, ev *event.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evs = append(m.evs, ev)
	return nil
}

func TestHTTPEvaluationAndDecisionLog(t *testing.T) {
	e := engine(t)
	pub := &memPub{}
	t.Cleanup(func() { pub.mu.Lock(); defer pub.mu.Unlock(); eventtest.Check(t, pub.evs...) })
	e.Sink = LogSink{Pub: pub, Subject: "fb.acme.dev.decisions", Source: "//flyerbase/test"}
	srv := httptest.NewServer(Handler(e))
	defer srv.Close()

	body := `{"subject":{"type":"User","id":"bob"},"action":{"name":"get"},"resource":{"type":"Post","id":"shared"}}`
	res, err := http.Post(srv.URL+"/access/v1/evaluation", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out authzenResponse
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != 200 || !out.Decision || out.Context.Reasons[0] != "shared-with" || out.Context.Revision == "" {
		t.Fatalf("%d %+v", res.StatusCode, out)
	}
	if len(pub.evs) != 1 {
		t.Fatalf("want 1 decision event, got %d", len(pub.evs))
	}
	ev := pub.evs[0]
	if ev.Type != DecisionMade || ev.ID != out.Context.ID || ev.RulesetRevision != out.Context.Revision {
		t.Fatalf("%+v", ev)
	}
	if err := ev.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPBadRequestAndPlan(t *testing.T) {
	srv := httptest.NewServer(Handler(engine(t)))
	defer srv.Close()
	res, err := http.Post(srv.URL+"/access/v1/evaluation", "application/json",
		strings.NewReader(`{"subject":{"type":"User","id":"bob"},"action":{"name":"fly"},"resource":{"type":"Post","id":"x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 400 {
		t.Fatalf("unknown action should be 400, got %d", res.StatusCode)
	}
	_ = res.Body.Close()

	res, err = http.Post(srv.URL+"/access/v1/plan", "application/json",
		strings.NewReader(`{"subject":{"type":"Guest","id":"anonymous"},"action":"list","resourceType":"Post","context":{"limit":10}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var p Plan
	_ = json.NewDecoder(res.Body).Decode(&p)
	if p.Outcome != PlanConditional || len(p.Permits) != 1 {
		t.Fatalf("%+v", p)
	}
}
