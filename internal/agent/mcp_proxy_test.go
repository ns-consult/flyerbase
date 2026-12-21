package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/toolproxy"
)

// claims is a credential the proxy reads with TrustPayloadHeader.
type claims caller.Claims

func (c claims) Apply(r *http.Request) {
	b, _ := json.Marshal(caller.Claims(c))
	r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
}

// claimTokens gives the agent its own claims, and on-behalf claims for
// sessions: a crm:read agent acting for a salesperson.
type claimTokens struct{}

func (claimTokens) For(_ context.Context, _ *event.Event, onBehalfOf bool) (Credentials, error) {
	c := claims{Sub: "writer", Kind: "agent", Scope: "crm:read"}
	if onBehalfOf {
		c.ActOnBehalf, c.OboRoles = "sam", []string{"sales"}
	}
	return c, nil
}

// proxy runs the real tool proxy in front of the CRM, with the part 2a
// ruleset: agents with crm:read may call read-only tools only.
func proxy(t *testing.T, crmURL string) string {
	t.Helper()
	rs, err := rules.LoadDir("../toolproxy/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	up := &mcpclient.Server{Endpoint: crmURL}
	t.Cleanup(up.Close)
	p := &toolproxy.Proxy{Servers: map[string]*mcpclient.Server{crmURL: up}, Rules: rules.New(rs), TrustPayloadHeader: true}
	srv := httptest.NewServer(p.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestMCPThroughProxy(t *testing.T) {
	c := newCRM(t)
	rt, sc, _ := setup(t, nil)
	rt.Agent = mcpAgent(c.srv.URL, "lookup", "note")
	rt.Tokens = claimTokens{}
	custom, closeAll, err := ConnectMCP(context.Background(), rt.Agent, MCPOptions{ProxyURL: proxy(t, c.srv.URL), Tokens: claimTokens{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAll)
	if rt.Tools, err = BuildTools(rt.Agent, custom); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rt.Tools[0].Def.InputSchema), `"customer"`) || rt.Tools[0].Writes || !rt.Tools[1].Writes {
		t.Fatalf("tools listed through the proxy: %+v", rt.Tools)
	}
	sc.Reply = func(r modelgw.Request) (modelgw.Response, error) {
		if len(r.Messages) == 1 {
			return modelgw.Response{StopReason: modelgw.StopTool, Content: []modelgw.Part{
				{Type: modelgw.ToolUse, ID: "call-1", Name: "mcp_lookup", Input: json.RawMessage(`{"customer":"c1"}`)},
				{Type: modelgw.ToolUse, ID: "call-2", Name: "mcp_note", Input: json.RawMessage(`{"customer":"c1"}`)},
			}}, nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: "done"}}}, nil
	}
	trg := trigger(t, 0)
	ended, err := rt.Handle(context.Background(), trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	s, err := rt.load(context.Background(), trg)
	if err != nil || len(s.Steps) == 0 || len(s.Steps[0].Results) != 2 {
		t.Fatalf("%+v %v", s, err)
	}
	lookup, note := s.Steps[0].Results[0], s.Steps[0].Results[1]
	if lookup.IsError || !strings.Contains(lookup.Text, `"tier":"gold"`) {
		t.Fatalf("allowed call: %+v", lookup)
	}
	// The rules allow this agent read-only tools only: the model is told
	// why, and the server never sees the call.
	if !note.IsError || !strings.Contains(note.Text, "permission denied") || c.notes.Load() != 0 {
		t.Fatalf("denied call: %+v, %d notes", note, c.notes.Load())
	}
}

func TestMCPProxyNeedsTokens(t *testing.T) {
	c := newCRM(t)
	if _, _, err := ConnectMCP(context.Background(), mcpAgent(c.srv.URL, "lookup"), MCPOptions{ProxyURL: proxy(t, c.srv.URL)}); err == nil {
		t.Fatal("listing through the proxy without a token source was accepted")
	}
}
