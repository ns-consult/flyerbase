package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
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
	servers := map[string]*mcpServer{}
	out := Custom{}
	closeAll := func() {
		for _, s := range servers {
			s.close()
		}
	}
	for _, g := range a.Spec.Tools {
		if g.MCP == nil {
			continue
		}
		s, ok := servers[g.MCP.Server]
		if !ok {
			s = &mcpServer{endpoint: g.MCP.Server, http: hc, agent: a.Metadata.Name}
			servers[g.MCP.Server] = s
		}
		tools, err := s.list(ctx)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("agent %s: mcp server %s: %w", a.Metadata.Name, g.MCP.Server, err)
		}
		def, ok := tools[g.MCP.Tool]
		if !ok {
			closeAll()
			return nil, nil, fmt.Errorf("agent %s: mcp server %s has no tool %q", a.Metadata.Name, g.MCP.Server, g.MCP.Tool)
		}
		out[MCPKey(*g.MCP)] = s.tool(*g.MCP, def)
	}
	return out, closeAll, nil
}

// mcpServer holds one client session, reopened when it drops.
type mcpServer struct {
	endpoint string
	http     *http.Client
	agent    string

	mu    sync.Mutex
	sess  *mcp.ClientSession
	tools map[string]*mcp.Tool
}

func (s *mcpServer) session(ctx context.Context) (*mcp.ClientSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		return s.sess, nil
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "flyerbase-agent-" + s.agent, Version: "v1"}, nil)
	sess, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: s.endpoint, HTTPClient: s.http}, nil)
	if err != nil {
		return nil, err
	}
	s.sess = sess
	return sess, nil
}

// drop forgets sess, if it is still the current session, so the next call
// opens a new one.
func (s *mcpServer) drop(sess *mcp.ClientSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == sess {
		_ = sess.Close()
		s.sess = nil
	}
}

func (s *mcpServer) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		_ = s.sess.Close()
		s.sess = nil
	}
}

func (s *mcpServer) list(ctx context.Context) (map[string]*mcp.Tool, error) {
	if s.tools != nil {
		return s.tools, nil
	}
	sess, err := s.session(ctx)
	if err != nil {
		return nil, err
	}
	tools := map[string]*mcp.Tool{}
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		tools[t.Name] = t
	}
	s.tools = tools
	return tools, nil
}

func (s *mcpServer) tool(g v1alpha1.MCPTool, def *mcp.Tool) Tool {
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
			res, err := s.call(ctx, g.Tool, args)
			if err != nil {
				return nil, err
			}
			return mcpResult(res)
		},
	}
}

// call runs a tool, reopening the session once if it has dropped (the
// server restarted, or forgot the session).
func (s *mcpServer) call(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var last error
	for range 2 {
		sess, err := s.session(ctx)
		if err != nil {
			return nil, fmt.Errorf("mcp server %s: %w", s.endpoint, err)
		}
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		s.drop(sess)
		last = err
	}
	return nil, fmt.Errorf("mcp server %s: %w", s.endpoint, last)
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
