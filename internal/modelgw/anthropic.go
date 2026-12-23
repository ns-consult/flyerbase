package modelgw

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Provider answers a request with a given provider model.
type Provider interface {
	Complete(ctx context.Context, m v1alpha1.ModelSpec, r Request) (Response, error)
}

// Anthropic calls the Claude Messages API. The SDK reads credentials from
// the environment (ANTHROPIC_API_KEY or a workload identity federation
// setup), which only the gateway's pod has.
type Anthropic struct {
	Client anthropic.Client
}

// NewAnthropic returns a provider using the SDK's default credentials.
func NewAnthropic(opts ...option.RequestOption) *Anthropic {
	return &Anthropic{Client: anthropic.NewClient(opts...)}
}

// Complete implements Provider.
func (a *Anthropic) Complete(ctx context.Context, m v1alpha1.ModelSpec, r Request) (Response, error) {
	limit := r.MaxTokens
	if limit == 0 || (m.MaxTokens > 0 && limit > m.MaxTokens) {
		limit = m.MaxTokens
	}
	if limit == 0 {
		limit = 16000
	}
	p := anthropic.MessageNewParams{Model: m.Model, MaxTokens: int64(limit)}
	if r.System != "" {
		p.System = []anthropic.TextBlockParam{{Text: r.System, CacheControl: anthropic.NewCacheControlEphemeralParam()}}
	}
	if m.Effort != "" {
		p.OutputConfig = anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(m.Effort)}
	}
	for _, t := range r.Tools {
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
			return Response{}, fmt.Errorf("tool %s: schema: %w", t.Name, err)
		}
		tp := anthropic.ToolParam{
			Name: t.Name, Description: anthropic.String(t.Description),
			InputSchema: anthropic.ToolInputSchemaParam{Properties: schema.Properties, Required: schema.Required},
		}
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: &tp})
	}
	for _, msg := range r.Messages {
		var blocks []anthropic.ContentBlockParamUnion
		for _, part := range msg.Content {
			switch part.Type {
			case Text:
				blocks = append(blocks, anthropic.NewTextBlock(part.Text))
			case Image:
				blocks = append(blocks, anthropic.NewImageBlockBase64(part.MediaType, part.Data))
			case ToolUse:
				var in any
				_ = json.Unmarshal(part.Input, &in)
				blocks = append(blocks, anthropic.NewToolUseBlock(part.ID, in, part.Name))
			case ToolResult:
				blocks = append(blocks, anthropic.NewToolResultBlock(part.ID, part.Text, part.IsError))
			default:
				return Response{}, fmt.Errorf("unknown part type %q", part.Type)
			}
		}
		if msg.Role == "assistant" {
			p.Messages = append(p.Messages, anthropic.NewAssistantMessage(blocks...))
		} else {
			p.Messages = append(p.Messages, anthropic.NewUserMessage(blocks...))
		}
	}

	res, err := a.send(ctx, p)
	if err != nil {
		return Response{}, err
	}
	out := Response{StopReason: string(res.StopReason), Model: res.Model,
		Usage: Usage{InputTokens: int(res.Usage.InputTokens), OutputTokens: int(res.Usage.OutputTokens)}}
	for _, b := range res.Content {
		switch v := b.AsAny().(type) {
		case anthropic.TextBlock:
			out.Content = append(out.Content, Part{Type: Text, Text: v.Text})
		case anthropic.ToolUseBlock:
			out.Content = append(out.Content, Part{Type: ToolUse, ID: v.ID, Name: v.Name, Input: v.Input})
		}
	}
	return out, nil
}

// send streams the answer and returns it whole. The SDK refuses a call that
// doesn't stream when its MaxTokens could take longer than 10 minutes.
func (a *Anthropic) send(ctx context.Context, p anthropic.MessageNewParams) (*anthropic.Message, error) {
	stream := a.Client.Messages.NewStreaming(ctx, p)
	defer func() { _ = stream.Close() }()
	var res anthropic.Message
	whole := false
	for stream.Next() {
		ev := stream.Current()
		if err := res.Accumulate(ev); err != nil {
			return nil, fmt.Errorf("claude: %w", err)
		}
		whole = whole || ev.Type == "message_stop"
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	// A connection that closes early ends the stream without an error.
	if !whole {
		return nil, fmt.Errorf("claude: the answer broke off before its end: %w", io.ErrUnexpectedEOF)
	}
	return &res, nil
}
