package modelgw

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"unicode"

	"go.opentelemetry.io/otel/attribute"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Embedding tasks: documents are what gets stored, queries what is
// searched with. Providers that tune vectors for retrieval use the task.
const (
	TaskDocument = "document"
	TaskQuery    = "query"
)

// Limits on one embed call.
const (
	MaxEmbedInputs    = 100
	MaxEmbedInputSize = 32 << 10
)

// EmbedRequest asks for one vector per input text.
type EmbedRequest struct {
	// Model names a Model resource with an embedding provider model.
	Model string   `json:"model"`
	Input []string `json:"input"`
	// Task is document (default) or query.
	Task string `json:"task,omitempty"`
	// Session, for an agent, counts the call against that session's
	// budget. Workloads (the vector indexer) send none.
	Session string `json:"session,omitempty"`
}

// EmbedResponse holds the vectors, in input order.
type EmbedResponse struct {
	Vectors    [][]float32 `json:"vectors"`
	Dimensions int         `json:"dimensions"`
	// Model is the provider model that answered.
	Model string `json:"model"`
	// Usage counts input tokens; OutputTokens is always 0.
	Usage Usage `json:"usage"`
}

// Embedder is a provider that makes embeddings.
type Embedder interface {
	Embed(ctx context.Context, m v1alpha1.ModelSpec, r EmbedRequest) (EmbedResponse, error)
}

// Embed makes embeddings for an agent or a workload. An agent's call with
// a session counts against that session's budget.
func (g *Gateway) Embed(ctx context.Context, p caller.Principal, r EmbedRequest) (EmbedResponse, error) {
	ctx, span := tracer.Start(ctx, "modelgw.embed")
	defer span.End()
	if p.AuthType != event.AuthAgent && p.AuthType != event.AuthWorkload {
		return EmbedResponse{}, fmt.Errorf("%w: only agents and workloads make embeddings", ErrForbidden)
	}
	if len(r.Input) == 0 || len(r.Input) > MaxEmbedInputs {
		return EmbedResponse{}, fmt.Errorf("%w: send 1 to %d inputs", ErrBadInput, MaxEmbedInputs)
	}
	for i, in := range r.Input {
		if len(in) > MaxEmbedInputSize {
			return EmbedResponse{}, fmt.Errorf("%w: input %d is over %d bytes", ErrBadInput, i, MaxEmbedInputSize)
		}
	}
	switch r.Task {
	case "":
		r.Task = TaskDocument
	case TaskDocument, TaskQuery:
	default:
		return EmbedResponse{}, fmt.Errorf("%w: task %q is not document or query", ErrBadInput, r.Task)
	}
	spec, ok := g.Models[r.Model]
	if !ok {
		return EmbedResponse{}, fmt.Errorf("%w: %q", ErrUnknownModel, r.Model)
	}
	emb, ok := g.Providers[spec.Provider].(Embedder)
	if !ok {
		return EmbedResponse{}, fmt.Errorf("%w: provider %q of model %q makes no embeddings", ErrUnknownModel, spec.Provider, r.Model)
	}
	span.SetAttributes(attribute.String("gen_ai.request.model", spec.Model),
		attribute.String("gen_ai.system", spec.Provider), attribute.String("gen_ai.operation.name", "embeddings"))

	budgeted := p.AuthType == event.AuthAgent && r.Session != ""
	limit := g.DefaultBudget
	if b, ok := g.Budgets[p.ID]; ok {
		limit = b
	}
	key := p.ID + "/" + r.Session
	if budgeted && limit > 0 {
		used, err := g.Budget.Used(ctx, key)
		if err != nil {
			return EmbedResponse{}, err
		}
		if used >= limit {
			g.emit(ctx, p, event.BudgetExhausted, r.Session, map[string]any{"session": r.Session, "used": used, "limit": limit})
			return EmbedResponse{}, fmt.Errorf("%w: session %s used %d of %d tokens", ErrBudget, r.Session, used, limit)
		}
	}

	res, err := emb.Embed(ctx, spec, r)
	if err != nil {
		return EmbedResponse{}, fmt.Errorf("provider: %w", err)
	}
	if len(res.Vectors) != len(r.Input) {
		return EmbedResponse{}, fmt.Errorf("provider: %d vectors for %d inputs", len(res.Vectors), len(r.Input))
	}
	if res.Model == "" {
		res.Model = spec.Model
	}
	if len(res.Vectors) > 0 {
		res.Dimensions = len(res.Vectors[0])
	}
	if budgeted {
		if _, err := g.Budget.Add(ctx, key, res.Usage.InputTokens); err != nil {
			return EmbedResponse{}, err
		}
	}
	span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", res.Usage.InputTokens))
	data := map[string]any{"model": r.Model, "providerModel": res.Model, "provider": spec.Provider,
		"task": r.Task, "inputs": len(r.Input), "inputTokens": res.Usage.InputTokens, "dimensions": res.Dimensions}
	scope := "embeddings"
	if r.Session != "" {
		data["session"] = r.Session
		scope = r.Session
	}
	g.emit(ctx, p, event.ModelEmbedded, scope, data)
	return res, nil
}

// Hash is a deterministic embedder for tests and offline demos: each word
// (lower-cased, letters and digits) is hashed into one of Dimensions
// buckets with a sign, and the vector is normalized. Texts that share
// words are close; nothing is called.
type Hash struct{}

// HashDimensions is Hash's vector length when the Model sets none.
const HashDimensions = 256

// Complete implements Provider: Hash only makes embeddings.
func (Hash) Complete(context.Context, v1alpha1.ModelSpec, Request) (Response, error) {
	return Response{}, errors.New("the hash provider only makes embeddings")
}

// Embed implements Embedder.
func (Hash) Embed(_ context.Context, m v1alpha1.ModelSpec, r EmbedRequest) (EmbedResponse, error) {
	dims := m.Dimensions
	if dims == 0 {
		dims = HashDimensions
	}
	out := EmbedResponse{Model: m.Model}
	for _, text := range r.Input {
		v := make([]float32, dims)
		words := strings.FieldsFunc(strings.ToLower(text), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
		for _, w := range words {
			h := fnv.New64a()
			_, _ = h.Write([]byte(w))
			x := h.Sum64()
			sign := float32(1)
			if x>>63 == 1 {
				sign = -1
			}
			v[x%uint64(dims)] += sign //nolint:gosec // dims is positive
		}
		var norm float64
		for _, f := range v {
			norm += float64(f) * float64(f)
		}
		if norm > 0 {
			n := float32(math.Sqrt(norm))
			for i := range v {
				v[i] /= n
			}
		}
		out.Vectors = append(out.Vectors, v)
		out.Usage.InputTokens += len(words)
	}
	return out, nil
}
