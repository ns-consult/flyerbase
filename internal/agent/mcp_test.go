package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

type lookupIn struct {
	Customer string `json:"customer" jsonschema:"the customer id"`
}

type lookupOut struct {
	Customer string `json:"customer"`
	Tier     string `json:"tier"`
}

// crm is an in-process MCP server with a read-only tool, a tool that
// writes and a tool that fails. restart drops every session, as a server
// restart does.
type crm struct {
	srv     *httptest.Server
	notes   atomic.Int32
	lookups atomic.Int32
	mu      sync.Mutex
	h       http.Handler
}

func newCRM(t *testing.T) *crm {
	c := &crm{}
	c.restart()
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		h := c.h
		c.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *crm) restart() {
	s := mcp.NewServer(&mcp.Implementation{Name: "crm", Version: "v1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "lookup", Description: "Look up a customer.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, in lookupIn) (*mcp.CallToolResult, lookupOut, error) {
			c.lookups.Add(1)
			return nil, lookupOut{Customer: in.Customer, Tier: "gold"}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "note", Description: "Add a note to a customer."},
		func(_ context.Context, _ *mcp.CallToolRequest, in lookupIn) (*mcp.CallToolResult, any, error) {
			c.notes.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "noted for " + in.Customer}}}, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "fails", Description: "Always fails."},
		func(context.Context, *mcp.CallToolRequest, lookupIn) (*mcp.CallToolResult, any, error) {
			return nil, nil, errors.New("customer service is closed")
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	c.mu.Lock()
	c.h = h
	c.mu.Unlock()
}

func mcpAgent(url string, tools ...string) *v1alpha1.Agent {
	a := writer()
	a.Spec.Tools = nil
	for _, tool := range tools {
		a.Spec.Tools = append(a.Spec.Tools, v1alpha1.ToolGrant{MCP: &v1alpha1.MCPTool{Server: url, Tool: tool}})
	}
	return a
}

func mcpTools(t *testing.T, a *v1alpha1.Agent) map[string]Tool {
	t.Helper()
	custom, closeAll, err := ConnectMCP(context.Background(), a, MCPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAll)
	tools, err := BuildTools(a, custom)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Tool{}
	for _, tool := range tools {
		out[tool.Def.Name] = tool
	}
	return out
}

func TestMCPTools(t *testing.T) {
	c := newCRM(t)
	a := mcpAgent(c.srv.URL, "lookup", "note", "fails")
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	tools := mcpTools(t, a)
	ctx := context.Background()

	lookup := tools["mcp_lookup"]
	if lookup.Writes || lookup.Def.Description != "Look up a customer." || !strings.Contains(string(lookup.Def.InputSchema), `"customer"`) {
		t.Fatalf("lookup: %+v %s", lookup, lookup.Def.InputSchema)
	}
	got, err := lookup.Run(ctx, Env{}, "call-1", json.RawMessage(`{"customer":"c1"}`))
	if b, _ := json.Marshal(got); err != nil || string(b) != `{"customer":"c1","tier":"gold"}` {
		t.Fatalf("lookup: %s %v", b, err)
	}

	note := tools["mcp_note"]
	if !note.Writes {
		t.Fatal("a tool without readOnlyHint must count as a write")
	}
	got, err = note.Run(ctx, Env{}, "call-2", json.RawMessage(`{"customer":"c1"}`))
	if b, _ := json.Marshal(got); err != nil || string(b) != `{"text":"noted for c1"}` {
		t.Fatalf("note: %s %v", b, err)
	}

	if _, err := tools["mcp_fails"].Run(ctx, Env{}, "call-3", json.RawMessage(`{"customer":"c1"}`)); err == nil ||
		!strings.Contains(err.Error(), "customer service is closed") {
		t.Fatalf("an error result must be an error: %v", err)
	}

	// The server restarts and forgets the session: the next call opens a
	// new one.
	c.restart()
	if _, err := lookup.Run(ctx, Env{}, "call-4", json.RawMessage(`{"customer":"c2"}`)); err != nil {
		t.Fatalf("after a restart: %v", err)
	}
	if c.lookups.Load() != 2 {
		t.Fatalf("lookups: %d", c.lookups.Load())
	}
}

func TestMCPGrantsAreChecked(t *testing.T) {
	c := newCRM(t)
	if _, _, err := ConnectMCP(context.Background(), mcpAgent(c.srv.URL, "nope"), MCPOptions{}); err == nil ||
		!strings.Contains(err.Error(), `has no tool "nope"`) {
		t.Fatalf("an unknown tool must refuse the agent: %v", err)
	}
	// BuildTools without ConnectMCP refuses rather than dropping the tool.
	if _, err := BuildTools(mcpAgent(c.srv.URL, "lookup"), nil); err == nil {
		t.Fatal("an unconnected mcp grant was accepted")
	}
	for name, g := range map[string]v1alpha1.ToolGrant{
		"no url":   {MCP: &v1alpha1.MCPTool{Server: "crm", Tool: "lookup"}},
		"no tool":  {MCP: &v1alpha1.MCPTool{Server: c.srv.URL}},
		"bad name": {MCP: &v1alpha1.MCPTool{Server: c.srv.URL, Tool: "lookup", Name: "look up"}},
		"both":     {Platform: ToolDataGet, MCP: &v1alpha1.MCPTool{Server: c.srv.URL, Tool: "lookup"}},
		"neither":  {},
	} {
		a := writer()
		a.Spec.Tools = []v1alpha1.ToolGrant{g}
		if err := a.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
	}
}

// A shadow revision calls the read-only tool but not the one that writes.
func TestMCPShadowSkipsWrites(t *testing.T) {
	c := newCRM(t)
	rt, sc, _ := setup(t, nil)
	rt.Agent = mcpAgent(c.srv.URL, "lookup", "note")
	tools := mcpTools(t, rt.Agent)
	rt.Tools = []Tool{tools["mcp_lookup"], tools["mcp_note"]}
	rt.Shadow = true
	sc.Reply = func(r modelgw.Request) (modelgw.Response, error) {
		if len(r.Messages) == 1 {
			return modelgw.Response{StopReason: modelgw.StopTool, Content: []modelgw.Part{
				{Type: modelgw.ToolUse, ID: "call-1", Name: "mcp_lookup", Input: json.RawMessage(`{"customer":"c1"}`)},
				{Type: modelgw.ToolUse, ID: "call-2", Name: "mcp_note", Input: json.RawMessage(`{"customer":"c1"}`)},
			}}, nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: "done"}}}, nil
	}
	ended, err := rt.Handle(context.Background(), trigger(t, 0))
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	if c.lookups.Load() != 1 || c.notes.Load() != 0 {
		t.Fatalf("shadow: %d lookups, %d notes", c.lookups.Load(), c.notes.Load())
	}
}
