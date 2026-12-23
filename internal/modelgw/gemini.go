package modelgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"google.golang.org/genai"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Gemini calls Google's Gemini models through the official Go SDK, on
// either backend:
//
//   - Vertex AI (Config.Backend genai.BackendVertexAI): credentials are the
//     pod's Application Default Credentials, which on GKE come from
//     workload identity, so no key exists anywhere.
//   - The Gemini API: an API key from the environment (GEMINI_API_KEY),
//     which only the gateway's pod has.
//
// The client is made on first use, so a gateway with no Gemini model
// configured never needs Google credentials.
type Gemini struct {
	Config genai.ClientConfig
	// Safety, when set, replaces the API's default safety settings on
	// every request. Empty keeps Google's defaults; the hosted gateway
	// never sets it. flyerbase-redteam sets it only with -gemini-safety off.
	Safety []*genai.SafetySetting

	once   sync.Once
	client *genai.Client
	err    error
}

func (g *Gemini) models(ctx context.Context) (*genai.Models, error) {
	g.once.Do(func() {
		cfg := g.Config
		g.client, g.err = genai.NewClient(context.WithoutCancel(ctx), &cfg)
	})
	if g.err != nil {
		return nil, fmt.Errorf("gemini client: %w", g.err)
	}
	return g.client.Models, nil
}

// thinkingLevels maps a Model's effort onto Gemini thinking levels.
var thinkingLevels = map[string]genai.ThinkingLevel{
	"minimal": genai.ThinkingLevelMinimal, "low": genai.ThinkingLevelLow, "medium": genai.ThinkingLevelMedium,
	"high": genai.ThinkingLevelHigh, "xhigh": genai.ThinkingLevelXhigh, "max": genai.ThinkingLevelXhigh,
}

// refusals are the finish reasons that mean the model declined.
var refusals = map[genai.FinishReason]bool{
	genai.FinishReasonSafety: true, genai.FinishReasonProhibitedContent: true, genai.FinishReasonBlocklist: true,
	genai.FinishReasonSPII: true, genai.FinishReasonImageSafety: true, genai.FinishReasonImageProhibitedContent: true,
	genai.FinishReasonRecitation: true,
}

// Complete implements Provider.
func (g *Gemini) Complete(ctx context.Context, m v1alpha1.ModelSpec, r Request) (Response, error) {
	cfg, contents, err := geminiRequest(m, r)
	if err != nil {
		return Response{}, err
	}
	if len(g.Safety) > 0 {
		cfg.SafetySettings = g.Safety
	}
	models, err := g.models(ctx)
	if err != nil {
		return Response{}, err
	}
	res, err := models.GenerateContent(ctx, m.Model, contents, cfg)
	if err != nil {
		return Response{}, err
	}
	return geminiResponse(m, r, res), nil
}

func geminiRequest(m v1alpha1.ModelSpec, r Request) (*genai.GenerateContentConfig, []*genai.Content, error) {
	limit := r.MaxTokens
	if limit == 0 || (m.MaxTokens > 0 && limit > m.MaxTokens) {
		limit = m.MaxTokens
	}
	cfg := &genai.GenerateContentConfig{MaxOutputTokens: int32(limit)} //nolint:gosec // bounded by the Model
	if r.System != "" {
		cfg.SystemInstruction = genai.NewContentFromText(r.System, genai.RoleUser)
	}
	if m.Effort != "" {
		lvl, ok := thinkingLevels[m.Effort]
		if !ok {
			return nil, nil, fmt.Errorf("gemini: unknown effort %q", m.Effort)
		}
		cfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: lvl}
	}
	if len(r.Tools) > 0 {
		decls := make([]*genai.FunctionDeclaration, 0, len(r.Tools))
		for _, t := range r.Tools {
			var schema any
			if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
				return nil, nil, fmt.Errorf("tool %s: schema: %w", t.Name, err)
			}
			decls = append(decls, &genai.FunctionDeclaration{Name: t.Name, Description: t.Description, ParametersJsonSchema: schema})
		}
		cfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}

	// A function response names its function; ours carry only the call id.
	names := map[string]string{}
	var contents []*genai.Content
	for _, msg := range r.Messages {
		role := genai.RoleUser
		if msg.Role == "assistant" {
			role = genai.RoleModel
		}
		c := &genai.Content{Role: role}
		for _, part := range msg.Content {
			gp := &genai.Part{}
			switch part.Type {
			case Text:
				gp.Text = part.Text
			case Image:
				data, err := base64.StdEncoding.DecodeString(part.Data)
				if err != nil {
					return nil, nil, fmt.Errorf("image part: %w", err)
				}
				gp.InlineData = &genai.Blob{MIMEType: part.MediaType, Data: data}
			case ToolUse:
				var args map[string]any
				if len(part.Input) > 0 {
					if err := json.Unmarshal(part.Input, &args); err != nil {
						return nil, nil, fmt.Errorf("tool call %s: input: %w", part.ID, err)
					}
				}
				names[part.ID] = part.Name
				gp.FunctionCall = &genai.FunctionCall{ID: providerCallID(part.ID), Name: part.Name, Args: args}
			case ToolResult:
				key := "output"
				if part.IsError {
					key = "error"
				}
				var v any = part.Text
				if !part.IsError {
					var structured any
					if json.Unmarshal([]byte(part.Text), &structured) == nil {
						v = structured
					}
				}
				gp.FunctionResponse = &genai.FunctionResponse{ID: providerCallID(part.ID), Name: names[part.ID], Response: map[string]any{key: v}}
			default:
				return nil, nil, fmt.Errorf("unknown part type %q", part.Type)
			}
			if part.Signature != "" {
				sig, err := base64.StdEncoding.DecodeString(part.Signature)
				if err != nil {
					return nil, nil, fmt.Errorf("part signature: %w", err)
				}
				gp.ThoughtSignature = sig
			}
			c.Parts = append(c.Parts, gp)
		}
		contents = append(contents, c)
	}
	return cfg, contents, nil
}

// Gemini may leave function call ids empty. The runtime needs stable ids
// (writes are keyed by session and call id), so empty ones get an id from
// the turn and position, marked so it is not sent back as Gemini's own.
const localCallPrefix = "gemini-call-"

func providerCallID(id string) string {
	if strings.HasPrefix(id, localCallPrefix) {
		return ""
	}
	return id
}

func geminiResponse(m v1alpha1.ModelSpec, r Request, res *genai.GenerateContentResponse) Response {
	out := Response{Model: m.Model, StopReason: EndTurn}
	if res.ModelVersion != "" {
		out.Model = res.ModelVersion
	}
	if u := res.UsageMetadata; u != nil {
		out.Usage = Usage{
			InputTokens:  int(u.PromptTokenCount + u.ToolUsePromptTokenCount),
			OutputTokens: int(u.CandidatesTokenCount + u.ThoughtsTokenCount),
		}
	}
	if res.PromptFeedback != nil && res.PromptFeedback.BlockReason != "" {
		out.StopReason = Refusal
		return out
	}
	if len(res.Candidates) == 0 || res.Candidates[0].Content == nil {
		out.StopReason = Refusal
		return out
	}
	cand := res.Candidates[0]
	var pending string // a signature on a hidden thought part travels on
	for i, p := range cand.Content.Parts {
		sig := pending
		if len(p.ThoughtSignature) > 0 {
			sig = base64.StdEncoding.EncodeToString(p.ThoughtSignature)
		}
		switch {
		case p.Thought:
			// Reasoning is not recorded (agents spec, decision A3), but its
			// signature must reach the next turn.
			pending = sig
			continue
		case p.FunctionCall != nil:
			id := p.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("%s%d-%d", localCallPrefix, len(r.Messages), i)
			}
			in, _ := json.Marshal(p.FunctionCall.Args)
			if p.FunctionCall.Args == nil {
				in = []byte("{}")
			}
			out.Content = append(out.Content, Part{Type: ToolUse, ID: id, Name: p.FunctionCall.Name, Input: in, Signature: sig})
			out.StopReason = StopTool
		case p.Text != "":
			out.Content = append(out.Content, Part{Type: Text, Text: p.Text, Signature: sig})
		default:
			continue
		}
		pending = ""
	}
	switch {
	case out.StopReason == StopTool:
	case cand.FinishReason == genai.FinishReasonMaxTokens:
		out.StopReason = MaxTokens
	case refusals[cand.FinishReason]:
		out.StopReason = Refusal
	}
	return out
}

// ErrNoGeminiBackend is returned when a Gemini model is configured but the
// gateway has neither a Vertex AI project nor an API key.
var ErrNoGeminiBackend = errors.New("gemini: set -gemini-project for Vertex AI or GEMINI_API_KEY for the Gemini API")

// NewGemini picks the backend: Vertex AI when project is set (location
// defaults to "global"), otherwise the Gemini API with GEMINI_API_KEY or
// GOOGLE_API_KEY. With neither it returns ErrNoGeminiBackend.
func NewGemini(project, location string) (*Gemini, error) {
	if project != "" {
		if location == "" {
			location = "global"
		}
		return &Gemini{Config: genai.ClientConfig{Backend: genai.BackendVertexAI, Project: project, Location: location}}, nil
	}
	for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		if v := os.Getenv(k); v != "" {
			return &Gemini{Config: genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: v}}, nil
		}
	}
	return nil, ErrNoGeminiBackend
}

// geminiTasks maps embedding tasks onto Gemini task types.
var geminiTasks = map[string]string{TaskDocument: "RETRIEVAL_DOCUMENT", TaskQuery: "RETRIEVAL_QUERY"}

// Embed implements Embedder. The Gemini API reports no token counts for
// embeddings, so input tokens are estimated at four bytes a token there.
func (g *Gemini) Embed(ctx context.Context, m v1alpha1.ModelSpec, r EmbedRequest) (EmbedResponse, error) {
	cfg := &genai.EmbedContentConfig{TaskType: geminiTasks[r.Task]}
	if m.Dimensions > 0 {
		d := int32(m.Dimensions) //nolint:gosec // validated by LoadModel
		cfg.OutputDimensionality = &d
	}
	contents := make([]*genai.Content, 0, len(r.Input))
	for _, in := range r.Input {
		contents = append(contents, genai.NewContentFromText(in, genai.RoleUser))
	}
	models, err := g.models(ctx)
	if err != nil {
		return EmbedResponse{}, err
	}
	res, err := models.EmbedContent(ctx, m.Model, contents, cfg)
	if err != nil {
		return EmbedResponse{}, err
	}
	out := EmbedResponse{Model: m.Model}
	counted := false
	for _, e := range res.Embeddings {
		out.Vectors = append(out.Vectors, e.Values)
		if e.Statistics != nil {
			out.Usage.InputTokens += int(e.Statistics.TokenCount)
			counted = true
		}
	}
	if !counted {
		for _, in := range r.Input {
			out.Usage.InputTokens += (len(in) + 3) / 4
		}
	}
	return out, nil
}
