package tasks

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

func ruleset(t *testing.T, dir string) *rules.Engine {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs)
}

func serve(t *testing.T, e Env, az caller.Authorizer) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	(&API{Env: e, Rules: az, Source: "//test/tasks", TrustPayloadHeader: true}).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, srv *httptest.Server, claims *caller.Claims, queue, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/queues/"+queue+"/tasks", bytes.NewBufferString(body))
	if claims != nil {
		b, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

var (
	service = &caller.Claims{Sub: "resizer", Kind: "workload"}
	alice   = &caller.Claims{Sub: "alice"}
)

func TestEnqueueAPI(t *testing.T) {
	e, c := setup(t)
	srv := serve(t, e, ruleset(t, "testdata/ruleset"))

	status, out := post(t, srv, alice, "emails", `{"id":"welcome-alice","data":{"to":"alice"}}`)
	if status != http.StatusCreated || out["id"] != "welcome-alice" || out["duplicate"] != nil {
		t.Fatalf("alice enqueue: %d %v", status, out)
	}
	if status, out := post(t, srv, alice, "emails", `{"id":"welcome-alice","data":{"to":"alice"}}`); status != http.StatusCreated || out["duplicate"] != true || out["pending"] != true {
		t.Fatalf("repeat: %d %v", status, out)
	}
	ev, ok := next(t, c, 2*time.Second)
	if !ok || ev.ID != "welcome-alice" || ev.AuthType != event.AuthUser || ev.AuthID != "alice" || ev.Source != "//test/tasks" {
		t.Fatalf("task %+v", ev)
	}
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil || data["to"] != "alice" {
		t.Fatalf("data %s", ev.Data)
	}
	if _, ok := next(t, c, 300*time.Millisecond); ok {
		t.Fatal("a duplicate was delivered")
	}

	// Ids are per queue: the same id on another queue is a new task.
	if status, out := post(t, srv, service, "thumbnails", `{"id":"welcome-alice","data":1}`); status != http.StatusCreated || out["duplicate"] != nil {
		t.Fatalf("other queue: %d %v", status, out)
	}

	// The rules decide who may enqueue where.
	for name, c := range map[string]struct {
		claims *caller.Claims
		queue  string
	}{"user to another queue": {alice, "thumbnails"}, "guest": {nil, "emails"}} {
		if status, _ := post(t, srv, c.claims, c.queue, `{"data":{}}`); status != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, status)
		}
	}

	// A delay is reported back.
	status, out = post(t, srv, service, "emails", `{"data":{},"scheduleDelaySeconds":60}`)
	if at, _ := time.Parse(time.RFC3339, fmtString(out["at"])); status != http.StatusCreated || time.Until(at) < 59*time.Second {
		t.Fatalf("delayed: %d %v", status, out)
	}

	for name, body := range map[string]string{
		"no data":     `{}`,
		"both delays": `{"data":1,"scheduleDelaySeconds":5,"scheduleTime":"2030-01-01T00:00:00Z"}`,
		"negative":    `{"data":1,"scheduleDelaySeconds":-1}`,
		"too far":     `{"data":1,"scheduleDelaySeconds":2600000}`,
		"not json":    `data`,
	} {
		if status, _ := post(t, srv, service, "emails", body); status != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, status)
		}
	}
	if status, _ := post(t, srv, service, "Bad~Queue", `{"data":1}`); status != http.StatusBadRequest {
		t.Errorf("bad queue name: %d, want 400", status)
	}
}

func fmtString(v any) string { s, _ := v.(string); return s }

// A ruleset that does not know about queues closes them all.
func TestEnqueueClosedWithoutRules(t *testing.T) {
	e, _ := setup(t)
	srv := serve(t, e, ruleset(t, "../rules/testdata/ruleset"))
	if status, out := post(t, srv, alice, "emails", `{"data":1}`); status != http.StatusForbidden {
		t.Fatalf("%d %v, want 403", status, out)
	}
}

type brokenRules struct{}

func (brokenRules) Evaluate(context.Context, rules.Request) (rules.Decision, error) {
	return rules.Decision{}, errors.New("rules engine unreachable")
}

func TestEnqueueRulesOutage(t *testing.T) {
	e, _ := setup(t)
	srv := serve(t, e, brokenRules{})
	if status, _ := post(t, srv, service, "emails", `{"data":1}`); status != http.StatusInternalServerError {
		t.Fatalf("%d, want 500", status)
	}
}
