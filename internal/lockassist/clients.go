package lockassist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// MCPDesk is the desk over MCP. The server's HTTP client carries the
// assistant's token.
type MCPDesk struct{ Server *mcpclient.Server }

// ReviewNext implements Desk.
func (d MCPDesk) ReviewNext(ctx context.Context, problem string, skip []string) (desk.ReviewOut, error) {
	var out desk.ReviewOut
	err := d.call(ctx, desk.ToolReviewNext, desk.ReviewIn{Problem: problem, Skip: skip}, &out)
	return out, err
}

// Attack implements Desk.
func (d MCPDesk) Attack(ctx context.Context, in desk.AttackIn) (problems.AttackRecord, error) {
	var out problems.AttackRecord
	err := d.call(ctx, desk.ToolAttack, in, &out)
	if in.Tokens > 0 && errors.Is(err, ErrRefused) && strings.Contains(err.Error(), `additional properties ["tokens"]`) { // an older desk
		in.Tokens = 0
		err = d.call(ctx, desk.ToolAttack, in, &out)
	}
	return out, err
}

// call runs a tool. A tool's own error is the desk's answer, so asking
// again wouldn't change it: ErrRefused, or desk.ErrNoReview and
// desk.ErrOverBudget, which say that there is nothing to do now. The model reads
// the spec to attack and nothing else that the desk says, so what somebody
// wrote to the assistant stays unread on the board.
func (d MCPDesk) call(ctx context.Context, tool string, in, out any) error {
	res, err := d.Server.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in, Meta: mcp.Meta{desk.MetaUnattended: true}})
	if err != nil {
		return err
	}
	if res.IsError {
		var text strings.Builder
		for _, c := range res.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				text.WriteString(t.Text)
			}
		}
		for _, none := range []error{desk.ErrNoReview, desk.ErrOverBudget} {
			if more, ok := strings.CutPrefix(text.String(), none.Error()); ok {
				return fmt.Errorf("%w%s", none, more)
			}
		}
		return fmt.Errorf("%w: %s", ErrRefused, text.String())
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return nil
}

// GatewayModel is the model gateway, asked with the assistant's token.
type GatewayModel struct {
	Gateway agent.Gateway
	Tokens  agent.TokenSource
}

// Complete implements Model.
func (g GatewayModel) Complete(ctx context.Context, r modelgw.Request) (modelgw.Response, error) {
	creds, err := g.Tokens.For(ctx, nil, false)
	if err != nil {
		return modelgw.Response{}, fmt.Errorf("the assistant's token: %w", err)
	}
	return g.Gateway.Complete(ctx, creds, r)
}
