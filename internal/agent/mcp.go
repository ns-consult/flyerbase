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

// ConnectMCP connects to the MCP servers an agent's grants name, one
// client session per server, and returns their granted tools keyed by
// MCPKey, for BuildTools. Each tool takes its description and input schema
// from the server. A tool the server does not list is an error: nothing is
// silently dropped. The returned function closes the sessions.
func ConnectMCP(ctx context.Context, a *v1alpha1.Agent, hc *http.Client) (Custom, func(), error) {
	servers := map[string]*mcpclient.Server{}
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
			s = &mcpclient.Server{Endpoint: g.MCP.Server, HTTP: hc, Client: "flyerbase-agent-" + a.Metadata.Name}
			servers[g.MCP.Server] = s
		}
		tools, err := s.Tools(ctx)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("agent %s: %w", a.Metadata.Name, err)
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

func mcpTool(s *mcpclient.Server, g v1alpha1.MCPTool, def *mcp.Tool) Tool {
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
		Run: func(ctx context.Context, _ Env, _ string, input json.RawMessage) (any, error) {
			args := json.RawMessage(`{}`)
			if len(input) > 0 {
				args = input
			}
			res, err := s.Call(ctx, g.Tool, args)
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
