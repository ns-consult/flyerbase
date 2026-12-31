package diagnose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/permission"
)

// Path is where the tools are served, over MCP's streamable HTTP.
const Path = "/v1/diagnose"

const (
	maxBody  = 64 << 10
	callTime = 30 * time.Second
	atOnce   = 2
)

// The tools.
const (
	toolTrace     = "trace_operation"
	toolConsumers = "list_consumers"
)

// API serves the tools to people with the permission logs:read. Every call is written
// to the service's log, also one that is refused.
type API struct {
	Env  Env
	Auth caller.Authenticator
}

// Register adds the route.
func (a *API) Register(mux *http.ServeMux) {
	mux.Handle(Path, a.handler())
}

type actorKey struct{}

func (a *API) handler() http.Handler {
	srv := a.server()
	next := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			refuse(w, http.StatusRequestEntityTooLarge, "the request is too large")
			return
		}
		p, err := a.Auth.Principal(r)
		if err != nil {
			a.audit(r.Context(), "", toolOf(body), "refused: bad token", 0)
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			refuse(w, http.StatusUnauthorized, "sign in to use these tools")
			return
		}
		if !permission.Allows(p, permission.LogsRead) {
			a.audit(r.Context(), p.ID, toolOf(body), "refused: no permission", 0)
			if p.ID == "" {
				refuse(w, http.StatusUnauthorized, "sign in to use these tools")
				return
			}
			refuse(w, http.StatusForbidden, "your account needs the permission "+permission.LogsRead+", which the role "+permission.Admin+" has")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, p.ID)))
	})
}

// toolOf is the tool that a request calls, or what else it does. Only names that are
// known, since anybody can write anything there.
func toolOf(body []byte) string {
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &m) != nil || m.Method != "tools/call" {
		return "none"
	}
	switch m.Params.Name {
	case toolTrace, toolConsumers:
		return m.Params.Name
	}
	return "unknown"
}

// audit writes who called what, when (the line's time), and how it ended.
func (a *API) audit(ctx context.Context, actor, tool, outcome string, took time.Duration) {
	slog.InfoContext(ctx, "diagnostic tool", "by", actor, "tool", tool, "project", a.Env.Scope.Project, "env", a.Env.Scope.Env,
		"outcome", outcome, "ms", took.Milliseconds())
}

func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Consumers is the answer of list_consumers.
type Consumers struct {
	Functions []Consumer `json:"functions"`
}

func (a *API) server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "flyerbase-diagnose", Version: "1"}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	busy := make(chan struct{}, atOnce)
	mcp.AddTool(srv, &mcp.Tool{Name: toolTrace, Annotations: ro,
		Description: "Follow one operation through the environment: every document change with its correlation id, whether queries see it, how far each function that listens is with it (retries and failures included), the last stage that worked and what to look at next. It gives paths and states, never what is in a document or who wrote it."},
		tool(a, busy, toolTrace, a.Env.Trace))
	mcp.AddTool(srv, &mcp.Tool{Name: toolConsumers, Annotations: ro,
		Description: "List the functions that listen to events, the stalled ones first: how many events wait, since when, how many are tried again or were given up on, and what holds it up."},
		tool(a, busy, toolConsumers, func(ctx context.Context, _ struct{}) (Consumers, error) {
			all, err := a.Env.Consumers(ctx)
			return Consumers{Functions: all}, err
		}))
	return srv
}

// tool wraps a tool with its time limit, the limit on how many run at once, and the
// line in the log.
func tool[In, Out any](a *API, busy chan struct{}, name string, run func(context.Context, In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var none Out
		actor, _ := ctx.Value(actorKey{}).(string)
		if actor == "" {
			return nil, none, errors.New("not signed in")
		}
		start := time.Now()
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			a.audit(ctx, actor, name, "refused: busy", 0)
			return nil, none, errors.New("others are asking right now; try again in a few seconds")
		}
		ctx, cancel := context.WithTimeout(ctx, callTime)
		defer cancel()
		out, err := run(ctx, in)
		switch {
		case errors.Is(err, errAsk):
			a.audit(ctx, actor, name, "bad ask", time.Since(start))
			return nil, none, err
		case err != nil:
			a.audit(ctx, actor, name, "failed", time.Since(start))
			slog.ErrorContext(ctx, "diagnostic tool", "tool", name, "err", err)
			return nil, none, errors.New("the environment gave no answer in time; its services' logs have the reason")
		}
		a.audit(ctx, actor, name, "answered", time.Since(start))
		return nil, out, nil
	}
}
