// Package toolproxy is the egress point for agents' MCP tools (issue
// #221): it authenticates the caller, asks the rules engine whether the
// caller may call the tool, and only then forwards the call to the MCP
// server. Only servers in its allowlist are reached.
//
// Rules see action "callTool" on a Tool entity whose id is
// "{server}#{tool}", with attributes server, name and readOnly (the
// server's readOnlyHint). An agent acting on behalf of a person is
// evaluated twice, as everywhere (caller.Decide).
//
// A call made under a person's approval (a risk: high tool) names it in
// Ce-Approvalid; rules see it as context.approval, an entity the rules
// engine loads, so a made-up id loads nothing.
package toolproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// ActionCallTool is the rules action of a tool call.
const ActionCallTool = "callTool"

// Proxy serves /v1/tools/list and /v1/tools/call.
type Proxy struct {
	// Servers are the MCP servers the proxy may reach, by endpoint URL.
	Servers map[string]*mcpclient.Server
	// Rules decides each call.
	Rules caller.Authorizer
	// Verifier and TrustPayloadHeader authenticate callers, as in the
	// other services.
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
}

// ListRequest asks for a server's tools.
type ListRequest struct {
	Server string `json:"server"`
}

// ListResult is a server's tools as the server describes them.
type ListResult struct {
	Tools []*mcp.Tool `json:"tools"`
}

// CallRequest is one tool call.
type CallRequest struct {
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Handler serves the proxy's API.
func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/tools/list", p.list)
	mux.HandleFunc("POST /v1/tools/call", p.call)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

var (
	errDenied  = errors.New("permission denied")
	errUnknown = errors.New("not an allowed MCP server")
	errRules   = errors.New("rules engine unavailable")
)

func (p *Proxy) principal(w http.ResponseWriter, r *http.Request) (caller.Principal, bool) {
	pr, err := caller.Authenticator{Verifier: p.Verifier, TrustPayloadHeader: p.TrustPayloadHeader}.Principal(r)
	if err == nil && pr.AuthType == event.AuthUnauthenticated {
		// Tools reach outside the platform: no token, no call.
		err = caller.ErrUnauthenticated
	}
	if err != nil {
		if errors.Is(err, caller.ErrUnauthenticated) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		} else {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return pr, false
	}
	return pr, true
}

// list needs an authenticated caller, not a decision: a tool's name and
// schema are not data, and the runtime lists before any session starts.
func (p *Proxy) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.principal(w, r); !ok {
		return
	}
	var req ListRequest
	if !decode(w, r, &req) {
		return
	}
	s, ok := p.Servers[req.Server]
	if !ok {
		fail(w, errUnknown)
		return
	}
	tools, err := s.Tools(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	out := ListResult{Tools: []*mcp.Tool{}}
	for _, t := range tools {
		out.Tools = append(out.Tools, t)
	}
	slices.SortFunc(out.Tools, func(a, b *mcp.Tool) int { return strings.Compare(a.Name, b.Name) })
	reply(w, http.StatusOK, out)
}

func (p *Proxy) call(w http.ResponseWriter, r *http.Request) {
	pr, ok := p.principal(w, r)
	if !ok {
		return
	}
	var req CallRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Tool == "" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "tool is required"})
		return
	}
	s, ok := p.Servers[req.Server]
	if !ok {
		fail(w, errUnknown)
		return
	}
	ctx := r.Context()
	tools, err := s.Tools(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	def, ok := tools[req.Tool]
	if !ok {
		reply(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("%s has no tool %q", req.Server, req.Tool)})
		return
	}
	approval := r.Header.Get(dataapi.HeaderApproval)
	if approval != "" && !approvalID.MatchString(approval) {
		reply(w, http.StatusBadRequest, map[string]string{"error": "malformed " + dataapi.HeaderApproval})
		return
	}
	if err := p.allow(ctx, pr, req.Server, def, approval); err != nil {
		fail(w, err)
		return
	}
	args := req.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	res, err := s.Call(ctx, req.Tool, args)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, res)
}

// Resource is the Tool entity rules see for a call.
func Resource(server string, t *mcp.Tool) rules.Ref {
	readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint
	return rules.Ref{Type: "Tool", ID: server + "#" + t.Name, Properties: map[string]any{
		"server": server, "name": t.Name, "readOnly": readOnly,
	}}
}

var approvalID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (p *Proxy) allow(ctx context.Context, pr caller.Principal, server string, t *mcp.Tool, approval string) error {
	req := rules.Request{Action: ActionCallTool, Resource: Resource(server, t)}
	if approval != "" {
		req.Context = map[string]any{"approval": approval}
	}
	d, err := caller.Decide(ctx, p.Rules, pr, req)
	if rules.IsBadInput(err) {
		return errDenied
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errRules, err)
	}
	if !d.Allow {
		return errDenied
	}
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
		return false
	}
	return true
}

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDenied):
		reply(w, http.StatusForbidden, map[string]string{"error": "permission denied"})
	case errors.Is(err, errUnknown):
		reply(w, http.StatusForbidden, map[string]string{"error": errUnknown.Error()})
	case errors.Is(err, errRules):
		slog.Error("toolproxy", "err", err)
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": errRules.Error()})
	default:
		slog.Warn("toolproxy", "err", err)
		reply(w, http.StatusBadGateway, map[string]string{"error": "the MCP server failed"})
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
