// Package mcpclient keeps one MCP client session to a server reached over
// streamable HTTP: it lists tools once, calls them, and reopens the
// session once when the server has dropped it. The agent runtime and the
// tool proxy (internal/toolproxy) both use it.
package mcpclient

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server is a client of one MCP server.
type Server struct {
	// Endpoint is the server's streamable HTTP URL.
	Endpoint string
	// HTTP sends the requests (default http.DefaultClient).
	HTTP *http.Client
	// Client names this client to the server.
	Client string

	mu    sync.Mutex
	sess  *mcp.ClientSession
	tools map[string]*mcp.Tool
}

func (s *Server) session(ctx context.Context) (*mcp.ClientSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		return s.sess, nil
	}
	name := s.Client
	if name == "" {
		name = "flyerbase"
	}
	c := mcp.NewClient(&mcp.Implementation{Name: name, Version: "v1"}, nil)
	sess, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: s.Endpoint, HTTPClient: s.HTTP}, nil)
	if err != nil {
		return nil, err
	}
	s.sess = sess
	return sess, nil
}

// drop forgets sess, if it is still the current session, so the next call
// opens a new one.
func (s *Server) drop(sess *mcp.ClientSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == sess {
		_ = sess.Close()
		s.sess = nil
	}
}

// Close closes the session, if one is open.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != nil {
		_ = s.sess.Close()
		s.sess = nil
	}
}

// Tools lists the server's tools by name. The list is read once.
func (s *Server) Tools(ctx context.Context) (map[string]*mcp.Tool, error) {
	s.mu.Lock()
	cached := s.tools
	s.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	sess, err := s.session(ctx)
	if err != nil {
		return nil, fmt.Errorf("mcp server %s: %w", s.Endpoint, err)
	}
	tools := map[string]*mcp.Tool{}
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			s.drop(sess)
			return nil, fmt.Errorf("mcp server %s: %w", s.Endpoint, err)
		}
		tools[t.Name] = t
	}
	s.mu.Lock()
	s.tools = tools
	s.mu.Unlock()
	return tools, nil
}

// Call runs a tool, reopening the session once if it has dropped (the
// server restarted, or forgot the session). A tool that failed is a result
// with IsError set, not an error.
func (s *Server) Call(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	return s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

// CallTool is Call, for a call that carries more than the tool's name and its
// arguments, such as a _meta.
func (s *Server) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	var last error
	for range 2 {
		sess, err := s.session(ctx)
		if err != nil {
			return nil, fmt.Errorf("mcp server %s: %w", s.Endpoint, err)
		}
		res, err := sess.CallTool(ctx, params)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		s.drop(sess)
		last = err
	}
	return nil, fmt.Errorf("mcp server %s: %w", s.Endpoint, last)
}
