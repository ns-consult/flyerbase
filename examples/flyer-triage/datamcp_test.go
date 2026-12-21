package flyertriage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/datamcp"
	"github.com/ns-consult/flyerbase/internal/event"
)

// asCaller sends an agent's claims and the cause of its writes with every
// MCP request, as an agent that is not built on the Flyerbase runtime
// would send its token.
type asCaller struct{ h http.Header }

func (a asCaller) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range a.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpAs(t *testing.T, s stack, claims caller.Claims, cause *dataapi.Cause) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer((&datamcp.Server{DataURL: s.srv.URL}).Handler())
	t.Cleanup(srv.Close)
	h := http.Header{}
	cb, _ := json.Marshal(claims)
	h.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(cb))
	if cause != nil {
		cause.SetHeaders(h)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "outside-agent"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: &http.Client{Transport: asCaller{h}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func mcpCall(t *testing.T, cs *mcp.ClientSession, tool string, args any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			s = append(s, tc.Text)
		}
	}
	return res, strings.Join(s, " ")
}

// The platform MCP server gives an agent outside the Flyerbase runtime the
// data tools under the same rules: the demo ruleset decides every call.
func TestDataToolsOverMCP(t *testing.T) {
	s := dataStack(t)
	upload, _ := event.New(event.ObjectFinalized, "objects/flyers/alice/a.png",
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, nil)
	cause := dataapi.CauseOf(upload)
	ext := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "flyer-extractor-1",
		ActOnBehalf: "alice", Scope: "events:write flyers:read", Hops: 1}
	cs := mcpAs(t, s, ext, &cause)

	res, msg := mcpCall(t, cs, "data_create", map[string]any{"collection": "events", "id": "m1",
		"data": map[string]any{"owner": "alice", "status": "pending", "title": "Jazz night"}})
	if res.IsError {
		t.Fatalf("create: %s", msg)
	}
	ev, _, _, err := s.log.Current(context.Background(), "events/m1")
	if err != nil {
		t.Fatal(err)
	}
	if ev.AuthType != event.AuthAgent || ev.AuthID != "flyer-extractor" || ev.OnBehalfOf != "alice" || ev.CausationID != upload.ID {
		t.Errorf("written as %s %s for %q caused by %s", ev.AuthType, ev.AuthID, ev.OnBehalfOf, ev.CausationID)
	}

	// alice's authority is the ceiling here too.
	res, msg = mcpCall(t, cs, "data_create", map[string]any{"collection": "events", "id": "m2",
		"data": map[string]any{"owner": "bob", "status": "pending"}})
	if !res.IsError || !strings.Contains(msg, "403") {
		t.Errorf("write for bob: isError %v %q", res.IsError, msg)
	}

	// The checker may set status but not edit the title.
	chk := caller.Claims{Sub: "flyer-checker", Kind: "agent", AgentRev: "flyer-checker-1", Scope: "events:read events:check"}
	c2 := dataapi.Cause{CorrelationID: ev.CorrelationID, CausationID: ev.ID, Hops: ev.Hops}
	cc := mcpAs(t, s, chk, &c2)
	if res, msg := mcpCall(t, cc, "data_get", map[string]any{"path": "events/m1"}); res.IsError {
		t.Fatalf("checker get: %s", msg)
	}
	if res, msg := mcpCall(t, cc, "data_update", map[string]any{"path": "events/m1", "fields": map[string]any{"status": "ok", "flags": []any{}}}); res.IsError {
		t.Fatalf("checker update: %s", msg)
	}
	if res, msg := mcpCall(t, cc, "data_update", map[string]any{"path": "events/m1", "fields": map[string]any{"title": "x"}}); !res.IsError || !strings.Contains(msg, "403") {
		t.Errorf("checker title edit: isError %v %q", res.IsError, msg)
	}
	// The projection catches up with the log shortly after the write.
	for range 50 {
		res, msg = mcpCall(t, cc, "data_query", map[string]any{"collection": "events", "where": []any{map[string]any{"field": "status", "op": "==", "value": "ok"}}})
		if res.IsError || strings.Contains(msg, "events/m1") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if res.IsError || !strings.Contains(msg, "events/m1") {
		t.Errorf("checker query: isError %v %q", res.IsError, msg)
	}
}
