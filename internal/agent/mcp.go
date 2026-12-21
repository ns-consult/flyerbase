package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// MCPKey is the Custom key under which BuildTools looks for the tool an
// MCP grant names. ConnectMCP fills these keys.
func MCPKey(m v1alpha1.MCPTool) string { return "mcp " + m.Server + " " + m.Tool }

// MCPOptions says how the runtime reaches MCP servers.
type MCPOptions struct {
	// ProxyURL, when set, sends every list and call through the tool proxy
	// (flyerbase-tools), which asks the rules engine before each call.
	// Unset, the runtime connects to the servers directly.
	ProxyURL string
	// Tokens gets the agent's own token for listing through the proxy.
	Tokens TokenSource
	// HTTP sends the requests (default http.DefaultClient).
	HTTP *http.Client
}

// mcpBackend lists one server's tools and calls them.
type mcpBackend interface {
	Tools(ctx context.Context) (map[string]*mcp.Tool, error)
	Call(ctx context.Context, env Env, tool string, args json.RawMessage) (*mcp.CallToolResult, error)
	Close()
}

// ConnectMCP finds the tools an agent's MCP grants name, and returns them
// keyed by MCPKey, for BuildTools. Each tool takes its description and
// input schema from the server. A tool the server does not list is an
// error: nothing is silently dropped. The returned function closes any
// sessions.
func ConnectMCP(ctx context.Context, a *v1alpha1.Agent, o MCPOptions) (Custom, func(), error) {
	servers := map[string]mcpBackend{}
	out := Custom{}
	closeAll := func() {
		for _, s := range servers {
			s.Close()
		}
	}
	for _, g := range a.Spec.Tools {
		if g.MCP == nil {
			continue
		}
		s, ok := servers[g.MCP.Server]
		if !ok {
			if o.ProxyURL != "" {
				s = &proxied{base: strings.TrimRight(o.ProxyURL, "/"), server: g.MCP.Server, http: o.HTTP, tokens: o.Tokens}
			} else {
				s = directMCP{&mcpclient.Server{Endpoint: g.MCP.Server, HTTP: o.HTTP, Client: "flyerbase-agent-" + a.Metadata.Name}}
			}
			servers[g.MCP.Server] = s
		}
		tools, err := s.Tools(ctx)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("agent %s: mcp server %s: %w", a.Metadata.Name, g.MCP.Server, err)
		}
		def, ok := tools[g.MCP.Tool]
		if !ok {
			closeAll()
			return nil, nil, fmt.Errorf("agent %s: mcp server %s has no tool %q", a.Metadata.Name, g.MCP.Server, g.MCP.Tool)
		}
		out[MCPKey(*g.MCP)] = mcpTool(s, *g.MCP, def)
	}
	return out, closeAll, nil
}

// directMCP talks to the server itself.
type directMCP struct{ s *mcpclient.Server }

func (d directMCP) Tools(ctx context.Context) (map[string]*mcp.Tool, error) { return d.s.Tools(ctx) }
func (d directMCP) Call(ctx context.Context, _ Env, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	return d.s.Call(ctx, tool, args)
}
func (d directMCP) Close() { d.s.Close() }

// proxied goes through the tool proxy: listing as the agent itself, each
// call with the session's credentials, so the rules see who the agent acts
// for.
type proxied struct {
	base, server string
	http         *http.Client
	tokens       TokenSource
}

func (p *proxied) Tools(ctx context.Context) (map[string]*mcp.Tool, error) {
	if p.tokens == nil {
		return nil, errors.New("listing through the tool proxy needs the agent's token source")
	}
	creds, err := p.tokens.For(ctx, nil, false)
	if err != nil {
		return nil, fmt.Errorf("agent token: %w", err)
	}
	var res struct {
		Tools []*mcp.Tool `json:"tools"`
	}
	if err := (httpClient{base: p.base, http: p.http, creds: creds}).do(ctx, http.MethodPost, "/v1/tools/list",
		map[string]string{"server": p.server}, &res); err != nil {
		return nil, err
	}
	out := map[string]*mcp.Tool{}
	for _, t := range res.Tools {
		out[t.Name] = t
	}
	return out, nil
}

func (p *proxied) Call(ctx context.Context, env Env, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var res mcp.CallToolResult
	c := httpClient{base: p.base, http: p.http, creds: env.Creds}
	if env.Session != nil {
		// The proxy hands the approval a call runs under to the rules. Only
		// a checked approval of a risk: high call is sent: a project whose
		// callTool context declares no approval is not affected otherwise.
		cause := env.Session.Cause()
		cause.ApprovalID = env.Approval
		c.cause = &cause
	}
	err := c.do(ctx, http.MethodPost, "/v1/tools/call",
		map[string]any{"server": p.server, "tool": tool, "arguments": args}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (p *proxied) Close() {}

func mcpTool(s mcpBackend, g v1alpha1.MCPTool, def *mcp.Tool) Tool {
	in, _ := json.Marshal(def.InputSchema)
	if len(in) == 0 || string(in) == "null" {
		in = []byte(`{"type":"object"}`)
	}
	desc := def.Description
	if desc == "" {
		desc = def.Title
	}
	return Tool{
		Def: modelgw.Tool{Name: g.ToolName(), Description: desc, InputSchema: in},
		// A tool the server does not promise is read-only may change
		// something, so a shadow revision does not call it.
		Writes: def.Annotations == nil || !def.Annotations.ReadOnlyHint,
		Run: func(ctx context.Context, env Env, _ string, input json.RawMessage) (any, error) {
			args := json.RawMessage(`{}`)
			if len(input) > 0 {
				args = input
			}
			res, err := s.Call(ctx, env, g.Tool, args)
			if err != nil {
				return nil, err
			}
			return mcpResult(res)
		},
	}
}

// mcpResult turns a tool result into what the model sees: the structured
// content if the server sent some, else the text. An error result is an
// error, so the model gets it as one.
func mcpResult(res *mcp.CallToolResult) (any, error) {
	var text []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text = append(text, t.Text)
		} else {
			b, _ := json.Marshal(c)
			text = append(text, string(b))
		}
	}
	if res.IsError {
		msg := strings.Join(text, "\n")
		if msg == "" {
			msg = "the tool failed"
		}
		return nil, errors.New(msg)
	}
	if res.StructuredContent != nil {
		return res.StructuredContent, nil
	}
	return map[string]any{"text": strings.Join(text, "\n")}, nil
}
