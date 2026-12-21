package toolproxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/rules"
)

type in struct {
	Customer string `json:"customer"`
}

type fixture struct {
	proxy   *httptest.Server
	crm     string
	notes   atomic.Int32
	refunds atomic.Int32
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	s := mcp.NewServer(&mcp.Implementation{Name: "crm", Version: "v1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "lookup", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, a in) (*mcp.CallToolResult, map[string]string, error) {
			return nil, map[string]string{"customer": a.Customer, "tier": "gold"}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "note"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ in) (*mcp.CallToolResult, any, error) {
			f.notes.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "noted"}}}, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "refund"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ in) (*mcp.CallToolResult, any, error) {
			f.refunds.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "refunded"}}}, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "fails", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
			return nil, nil, errors.New("closed today")
		})
	crm := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	t.Cleanup(crm.Close)
	f.crm = crm.URL

	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	srv := &mcpclient.Server{Endpoint: crm.URL}
	t.Cleanup(srv.Close)
	eng := rules.New(rs)
	approval := func(decision string) rules.Loaded {
		return rules.Loaded{Attrs: map[string]any{"decision": decision, "agent": "triage", "tool": "mcp_refund"}}
	}
	eng.Loader = rules.MapLoader{
		types.NewEntityUID("Approval", "ap-ok"):     approval("granted"),
		types.NewEntityUID("Approval", "ap-denied"): approval("denied"),
	}
	p := &Proxy{Servers: map[string]*mcpclient.Server{crm.URL: srv}, Rules: eng, TrustPayloadHeader: true}
	f.proxy = httptest.NewServer(p.Handler())
	t.Cleanup(f.proxy.Close)
	return f
}

func token(c caller.Claims) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// An agent with crm:read, acting for a salesperson.
var (
	reader     = caller.Claims{Sub: "triage", Kind: "agent", Scope: "crm:read", ActOnBehalf: "sam", OboRoles: []string{"sales"}}
	notSales   = caller.Claims{Sub: "triage", Kind: "agent", Scope: "crm:read", ActOnBehalf: "ola", OboRoles: []string{"support"}}
	noScope    = caller.Claims{Sub: "triage", Kind: "agent", ActOnBehalf: "sam", OboRoles: []string{"sales"}}
	salesHuman = caller.Claims{Sub: "sam", Roles: []string{"sales"}}
)

func (f *fixture) post(t *testing.T, who *caller.Claims, path string, body any) (int, map[string]any) {
	t.Helper()
	return f.postWith(t, who, "", path, body)
}

func (f *fixture) postWith(t *testing.T, who *caller.Claims, approval, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, f.proxy.URL+path, bytes.NewReader(b))
	if who != nil {
		req.Header.Set(caller.PayloadHeader, token(*who))
	}
	if approval != "" {
		req.Header.Set(dataapi.HeaderApproval, approval)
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

func TestCall(t *testing.T) {
	f := setup(t)
	call := func(tool string) map[string]any {
		return map[string]any{"server": f.crm, "tool": tool, "arguments": map[string]string{"customer": "c1"}}
	}

	code, out := f.post(t, &reader, "/v1/tools/call", call("lookup"))
	if sc, _ := out["structuredContent"].(map[string]any); code != 200 || sc["tier"] != "gold" {
		t.Fatalf("lookup: %d %v", code, out)
	}
	// A tool that failed is a result the agent sees, not a proxy error.
	if code, out := f.post(t, &reader, "/v1/tools/call", call("fails")); code != 200 || out["isError"] != true {
		t.Fatalf("fails: %d %v", code, out)
	}

	for name, c := range map[string]struct {
		who  *caller.Claims
		body any
		want int
	}{
		"agent rules allow only read-only tools": {&reader, call("note"), 403},
		"the user half must allow too":           {&notSales, call("lookup"), 403},
		"no scope":                               {&noScope, call("lookup"), 403},
		"unauthenticated":                        {nil, call("lookup"), 401},
		"server not allowed":                     {&reader, map[string]any{"server": "https://elsewhere.example/mcp", "tool": "lookup"}, 403},
		"no such tool":                           {&reader, call("nope"), 404},
		"no tool":                                {&reader, map[string]any{"server": f.crm}, 400},
		"unknown field":                          {&reader, map[string]any{"server": f.crm, "tool": "lookup", "x": 1}, 400},
	} {
		if code, out := f.post(t, c.who, "/v1/tools/call", c.body); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, out, c.want)
		}
	}
	if f.notes.Load() != 0 {
		t.Fatalf("a denied call reached the server %d times", f.notes.Load())
	}

	// A salesperson calling directly may use the writing tool.
	if code, out := f.post(t, &salesHuman, "/v1/tools/call", call("note")); code != 200 || f.notes.Load() != 1 {
		t.Fatalf("note as sales: %d %v", code, out)
	}
}

// A refund runs only under a granted approval the rules engine can load.
func TestCallUnderApproval(t *testing.T) {
	f := setup(t)
	refunder := caller.Claims{Sub: "triage", Kind: "agent", Scope: "crm:refund", ActOnBehalf: "sam", OboRoles: []string{"sales"}}
	refund := map[string]any{"server": f.crm, "tool": "refund", "arguments": map[string]string{"customer": "c1"}}
	for approval, want := range map[string]int{
		"":           403, // no approval
		"ap-denied":  403,
		"ap-made-up": 403, // loads nothing
		"bad id!":    400,
	} {
		if code, out := f.postWith(t, &refunder, approval, "/v1/tools/call", refund); code != want {
			t.Errorf("approval %q: %d %v, want %d", approval, code, out, want)
		}
	}
	if f.refunds.Load() != 0 {
		t.Fatalf("an unapproved refund reached the server %d times", f.refunds.Load())
	}
	// Both halves see the approval: the agent's grant and the salesperson's.
	if code, out := f.postWith(t, &refunder, "ap-ok", "/v1/tools/call", refund); code != 200 || f.refunds.Load() != 1 {
		t.Fatalf("approved refund: %d %v", code, out)
	}
	// A person calling directly is held to the same forbid.
	if code, _ := f.post(t, &salesHuman, "/v1/tools/call", refund); code != 403 {
		t.Fatalf("unapproved refund by a person: %d", code)
	}
	// An approval does not widen the grant: without crm:refund, no refund.
	if code, _ := f.postWith(t, &reader, "ap-ok", "/v1/tools/call", refund); code != 403 {
		t.Fatalf("approved refund without the scope: %d", code)
	}
}

func TestList(t *testing.T) {
	f := setup(t)
	code, out := f.post(t, &reader, "/v1/tools/list", map[string]any{"server": f.crm})
	if tools, _ := out["tools"].([]any); code != 200 || len(tools) != 4 {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, _ := f.post(t, nil, "/v1/tools/list", map[string]any{"server": f.crm}); code != 401 {
		t.Fatalf("unauthenticated list: %d", code)
	}
	if code, _ := f.post(t, &reader, "/v1/tools/list", map[string]any{"server": "https://elsewhere.example/mcp"}); code != 403 {
		t.Fatalf("list of a server not allowed: %d", code)
	}
}
