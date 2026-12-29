package flyertriage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Collections and their Cedar types in this demo.
var (
	Types       = map[string]string{"events": "Event", "approvals": "Approval", "boards": "Board"}
	Collections = map[string]string{"Event": "events", "Approval": "approvals", "Board": "boards"}
)

type stack struct {
	srv *httptest.Server
	log *commitlog.Log
	api *dataapi.API
}

// dataStack runs the Data API with the demo rules over an embedded NATS and
// the test Postgres (skipped without FLYERBASE_TEST_PG).
func dataStack(t *testing.T) stack {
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
	// Approvals are retyped document events: check they carry their own
	// contract (dataschema and data), as every other event on the log.
	t.Cleanup(func() {
		eventtest.CheckStream(t, js, scope.Stream(), func(s string) bool { return s == scope.ReadCheckPrefix() })
	})
	rs, err := rules.LoadDir("rules")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: Collections}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: Types,
		Source: "//flyerbase/projects/demo/envs/dev/databases/default", TrustPayloadHeader: true,
		Domain: map[string]dataapi.DomainEvents{"approvals": dataapi.ApprovalEvents}}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	t.Cleanup(srv.Close)
	return stack{srv: srv, log: l, api: api}
}

func (s stack) do(t *testing.T, claims caller.Claims, method, path string, body any, cause *dataapi.Cause) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, s.srv.URL+"/v1/documents/"+path, bytes.NewReader(b))
	cb, _ := json.Marshal(claims)
	req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(cb))
	if cause != nil {
		cause.SetHeaders(req.Header)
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

func TestAgentWriteJoinsTheChain(t *testing.T) {
	s := dataStack(t)
	upload, _ := event.New(event.ObjectFinalized, "objects/flyers/alice/a.png",
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, nil)
	upload.Taint = "untrusted-content"
	cause := dataapi.CauseOf(upload)

	ext := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "flyer-extractor-1",
		ActOnBehalf: "alice", Scope: "events:write flyers:read", Hops: 1}
	doc := map[string]any{"owner": "alice", "status": "pending", "title": "Jazz night"}

	st, out := s.do(t, ext, "POST", "events/e1", doc, &cause)
	if st != 201 {
		t.Fatalf("extractor create: %d %v", st, out)
	}
	ev, _, _, err := s.log.Current(context.Background(), "events/e1")
	if err != nil {
		t.Fatal(err)
	}
	if ev.AuthType != event.AuthAgent || ev.AuthID != "flyer-extractor" || ev.OnBehalfOf != "alice" ||
		ev.AgentRevision != "flyer-extractor-1" {
		t.Errorf("who: %+v", ev)
	}
	if ev.CorrelationID != upload.CorrelationID || ev.CausationID != upload.ID || ev.Hops != 1 || ev.Taint != "untrusted-content" {
		t.Errorf("causality: corr %s cause %s hops %d taint %q", ev.CorrelationID, ev.CausationID, ev.Hops, ev.Taint)
	}

	// The same agent cannot write for bob: alice's authority is the ceiling.
	st, _ = s.do(t, ext, "POST", "events/e2", map[string]any{"owner": "bob", "status": "pending"}, &cause)
	if st != 403 {
		t.Errorf("write outside the user's authority: %d", st)
	}

	// A chain that is too deep is refused before it reaches the log.
	deep := cause
	deep.Hops = event.MaxHops
	st, _ = s.do(t, ext, "POST", "events/e3", doc, &deep)
	if st != 422 {
		t.Errorf("too deep: %d", st)
	}

	// The checker acts as itself and may only set status and flags.
	chk := caller.Claims{Sub: "flyer-checker", Kind: "agent", AgentRev: "flyer-checker-1", Scope: "events:read events:check"}
	c2 := dataapi.Cause{CorrelationID: ev.CorrelationID, CausationID: ev.ID, Hops: ev.Hops}
	st, out = s.do(t, chk, "PATCH", "events/e1?updateMask=status,flags", map[string]any{"status": "ok", "flags": []any{}}, &c2)
	if st != 200 {
		t.Fatalf("checker update: %d %v", st, out)
	}
	st, _ = s.do(t, chk, "PATCH", "events/e1?updateMask=title", map[string]any{"title": "x"}, &c2)
	if st != 403 {
		t.Errorf("checker title edit: %d", st)
	}
	ev2, _, _, _ := s.log.Current(context.Background(), "events/e1")
	if ev2.Hops != 2 || ev2.CausationID != ev.ID || ev2.OnBehalfOf != "" {
		t.Errorf("checker event: hops %d cause %s obo %q", ev2.Hops, ev2.CausationID, ev2.OnBehalfOf)
	}
}
