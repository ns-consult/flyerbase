package desk

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// errAway marks a call that the Data API didn't answer.
var errAway = errors.New("data api: no answer")

// away says whether err is the Data API being away or not ready, which passes by itself,
// and not something that it said about the call.
func away(err error) bool {
	switch status(err) {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return errors.Is(err, errAway)
}

// repeatable are the tools that a program can call again after a call that failed in the
// middle: they only read, or they give an agent what it holds already. Of the others a part
// may be written, and what their error says of that is the answer.
var repeatable = map[string]bool{
	ToolProblems: true, ToolBrief: true, ToolStatus: true, ToolLocks: true, ToolCard: true, ToolDiff: true, ToolHistory: true, ToolAttacks: true, ToolChanges: true,
	ToolNext: true, ToolWorkNext: true, ToolReviewNext: true, ToolReadNext: true, ToolJudgeNext: true, ToolWriteNext: true,
	ToolHeartbeat: true,
}

// notWhileAway answers such a tool's call with an error of the protocol, and not with one of
// the tool, while the Data API is away. A tool's error is the desk's word on the call: a
// program that waits for work or keeps a lease ends over it, and it asks again after the
// other kind.
func notWhileAway(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || err != nil || !repeatable[call.Params.Name] {
			return res, err
		}
		// What was said to the agent comes only once, so an answer that has it stays.
		if r, ok := res.(*mcp.CallToolResult); ok && r != nil && len(r.Meta) == 0 && away(r.GetError()) {
			slog.WarnContext(ctx, "the data api is away", "tool", call.Params.Name, "err", r.GetError())
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError,
				Message: "the desk can't reach its data at the moment, so try again in a few seconds: " + r.GetError().Error()}
		}
		return res, err
	}
}
