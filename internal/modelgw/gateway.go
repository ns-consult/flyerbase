package modelgw

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var tracer = telemetry.Tracer("modelgw")

// Errors the HTTP layer maps to status codes.
var (
	ErrUnknownModel = errors.New("unknown model")
	ErrBudget       = errors.New("budget exhausted")
	ErrForbidden    = errors.New("forbidden")
	ErrBadInput     = errors.New("bad request")
)

// Gateway serves POST /v1/complete to agents.
type Gateway struct {
	Models    map[string]v1alpha1.ModelSpec
	Providers map[string]Provider
	// Budgets are tokens per session for each agent; Default applies to
	// agents not listed. 0 means unlimited.
	Budgets       map[string]int
	DefaultBudget int
	// CorrelationBudget is tokens shared by every agent call in one causal
	// chain (the trigger's correlation id), so agents reacting to each
	// other's results cannot spend without bound. 0 means unlimited.
	CorrelationBudget int
	// Swarms with a token budget: every member agent's calls also draw on
	// the swarm's count for the current window (v1alpha1.SwarmBudget).
	Swarms []*v1alpha1.Swarm
	// Runs, when set, names the swarm run a correlation belongs to
	// (ADR-0015): calls in a run that is over are refused, and a run's
	// tokens are counted on their own line, limited by its budget.
	Runs RunStore
	// Now is the clock swarm windows are cut by. Nil: time.Now.
	Now    func() time.Time
	Budget BudgetStore
	// JS, when set, receives a model.v1.usage event per call and a
	// budget.v1.exhausted event when a session runs out.
	JS           jetstream.JetStream
	Project, Env string
	Source       string
	Auth         caller.Authenticator
}

// Complete runs one model call for agent within its session budget.
func (g *Gateway) Complete(ctx context.Context, p caller.Principal, r Request) (_ Response, err error) {
	ctx, span := tracer.Start(ctx, "modelgw.complete")
	defer span.End()
	if p.AuthType != event.AuthAgent {
		return Response{}, fmt.Errorf("%w: only agents call models", ErrForbidden)
	}
	if r.Session == "" || len(r.Messages) == 0 {
		return Response{}, fmt.Errorf("%w: session and messages are required", ErrBadInput)
	}
	spec, ok := g.Models[r.Model]
	if !ok {
		return Response{}, fmt.Errorf("%w: %q", ErrUnknownModel, r.Model)
	}
	prov, ok := g.Providers[spec.Provider]
	if !ok {
		return Response{}, fmt.Errorf("%w: no provider %q", ErrUnknownModel, spec.Provider)
	}
	// OpenTelemetry generative AI conventions (pinned; still development).
	span.SetAttributes(attribute.String("gen_ai.request.model", spec.Model),
		attribute.String("gen_ai.system", spec.Provider), attribute.String("flyerbase.agent", p.ID))

	lines := g.budgetLines(p, r.Session, r.Correlation)
	if g.Runs != nil && r.Correlation != "" {
		run, ok, err := g.Runs.Run(ctx, r.Correlation)
		if err != nil {
			return Response{}, fmt.Errorf("swarm run: %w", err)
		}
		if ok && run.Stopped {
			g.emit(ctx, p, event.BudgetExhausted, r.Session, map[string]any{
				"session": r.Session, "scope": "run", "run": run.Name, "correlation": r.Correlation})
			return Response{}, fmt.Errorf("%w: swarm run %s is over", ErrBudget, run.Name)
		}
		if ok {
			lines = append(lines, budgetLine{key: RunKey(r.Correlation), limit: run.Tokens, scope: "run", run: run.Name})
		}
	}
	left, err := g.check(ctx, p, r.Session, r.Correlation, lines)
	if err != nil {
		return Response{}, err
	}
	if left >= 0 && (r.MaxTokens == 0 || r.MaxTokens > left) {
		// Never let one answer blow far past the budget.
		r.MaxTokens = left
	}

	res, err := prov.Complete(ctx, spec, r)
	if err != nil {
		return Response{}, fmt.Errorf("provider: %w", err)
	}
	total, remaining, err := g.spend(ctx, lines, res.Usage.Total())
	if err != nil {
		return Response{}, err
	}
	res.BudgetRemaining = remaining
	span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", res.Usage.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", res.Usage.OutputTokens))
	g.emit(ctx, p, event.ModelUsage, r.Session, map[string]any{
		"session": r.Session, "model": r.Model, "providerModel": res.Model, "provider": spec.Provider,
		"inputTokens": res.Usage.InputTokens, "outputTokens": res.Usage.OutputTokens,
		"sessionTokens": total, "stopReason": res.StopReason,
	})
	return res, nil
}

// budgetLine is one counter an agent call draws on.
type budgetLine struct {
	key   string
	limit int // 0: counted, not limited
	scope string
	swarm *v1alpha1.Swarm // scope swarm
	run   string          // scope run
}

// budgetLines are the session's counter, always first, and, with
// CorrelationBudget and a correlation, the causal chain's.
func (g *Gateway) budgetLines(p caller.Principal, session, correlation string) []budgetLine {
	limit := g.DefaultBudget
	if b, ok := g.Budgets[p.ID]; ok {
		limit = b
	}
	lines := []budgetLine{{key: p.ID + "/" + session, limit: limit, scope: "session"}}
	if g.CorrelationBudget > 0 && correlation != "" {
		lines = append(lines, budgetLine{key: "correlation/" + correlation, limit: g.CorrelationBudget, scope: "correlation"})
	}
	for _, sw := range g.Swarms {
		if _, ok := sw.Member(p.ID); !ok || sw.Spec.Budget.Tokens <= 0 {
			continue
		}
		lines = append(lines, budgetLine{key: SwarmKey(sw, g.now()), limit: sw.Spec.Budget.Tokens, scope: "swarm", swarm: sw})
	}
	return lines
}

// check refuses a call when any limited line is used up, and returns the
// tokens left on the tightest one (-1: unlimited).
func (g *Gateway) check(ctx context.Context, p caller.Principal, session, correlation string, lines []budgetLine) (int, error) {
	left := -1
	for _, l := range lines {
		if l.limit <= 0 {
			continue
		}
		used, err := g.Budget.Used(ctx, l.key)
		if err != nil {
			return 0, err
		}
		if used >= l.limit {
			if l.scope == "swarm" {
				g.emit(ctx, p, event.SwarmBudgetExhausted, session, map[string]any{
					"swarm": l.swarm.Metadata.Name, "agent": p.ID, "session": session, "used": used, "limit": l.limit,
					"window": l.swarm.BudgetWindow().String(),
				})
				return 0, fmt.Errorf("%w: swarm %s used %d of %d tokens this window", ErrBudget, l.swarm.Metadata.Name, used, l.limit)
			}
			data := map[string]any{"session": session, "used": used, "limit": l.limit, "scope": l.scope}
			what := "session " + session
			switch l.scope {
			case "correlation":
				data["correlation"] = correlation
				what = "correlation " + correlation
			case "run":
				data["correlation"], data["run"] = correlation, l.run
				what = "swarm run " + l.run
			}
			g.emit(ctx, p, event.BudgetExhausted, session, data)
			return 0, fmt.Errorf("%w: %s used %d of %d tokens", ErrBudget, what, used, l.limit)
		}
		if left < 0 || l.limit-used < left {
			left = l.limit - used
		}
	}
	return left, nil
}

// spend counts n tokens on every line. It returns the session's total and
// what is left on the tightest limited line (-1: unlimited).
func (g *Gateway) spend(ctx context.Context, lines []budgetLine, n int) (session, left int, err error) {
	left = -1
	for i, l := range lines {
		total, err := g.Budget.Add(ctx, l.key, n)
		if err != nil {
			return 0, 0, err
		}
		if i == 0 {
			session = total
		}
		if l.limit > 0 && (left < 0 || max(l.limit-total, 0) < left) {
			left = max(l.limit-total, 0)
		}
	}
	return session, left, nil
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// SwarmKey is the swarm's counter for the window holding t. Windows are
// cut from the Unix epoch, so every gateway replica agrees on them.
func SwarmKey(sw *v1alpha1.Swarm, t time.Time) string {
	w := sw.BudgetWindow()
	return fmt.Sprintf("swarm/%s/%d", sw.Metadata.Name, t.Truncate(w).Unix())
}

func (g *Gateway) emit(ctx context.Context, p caller.Principal, typ, session string, data any) {
	if g.JS == nil {
		return
	}
	ev, err := event.New(typ, "agents/"+p.ID+"/sessions/"+session, event.Origin{
		Source: g.Source, AuthType: event.AuthSystem, TraceParent: telemetry.TraceParent(ctx), Sensitivity: event.Internal,
	}, data)
	if err != nil {
		return
	}
	raw, _ := json.Marshal(ev)
	if _, err := g.JS.Publish(ctx, subject.AgentUsage(g.Project, g.Env, p.ID), raw, jetstream.WithMsgID(ev.ID)); err != nil {
		slog.Warn("usage event not recorded", "agent", p.ID, "err", err)
	}
}

// Handler serves POST /v1/complete.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/complete", func(w http.ResponseWriter, r *http.Request) {
		p, err := g.Auth.Principal(r)
		if err != nil {
			fail(w, http.StatusUnauthorized, err)
			return
		}
		var req Request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		res, err := g.Complete(r.Context(), p, req)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		g.failCall(w, err)
	})
	mux.HandleFunc("POST /v1/embed", func(w http.ResponseWriter, r *http.Request) {
		p, err := g.Auth.Principal(r)
		if err != nil {
			fail(w, http.StatusUnauthorized, err)
			return
		}
		var req EmbedRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		res, err := g.Embed(r.Context(), p, req)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		g.failCall(w, err)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return otelhttp.NewHandler(mux, "modelgw")
}

// failCall answers a failed call with the status its error maps to.
func (g *Gateway) failCall(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrBadInput), errors.Is(err, ErrUnknownModel):
		fail(w, http.StatusBadRequest, err)
	case errors.Is(err, ErrForbidden):
		fail(w, http.StatusForbidden, err)
	case errors.Is(err, ErrBudget):
		// Not retryable: a new session is needed, so not 429.
		fail(w, http.StatusPaymentRequired, err)
	default:
		slog.Error("model call failed", "err", err)
		fail(w, http.StatusBadGateway, errors.New("model provider failed"))
	}
}

func fail(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "code": strconv.Itoa(status)})
}

// BudgetStore counts tokens per agent session.
type BudgetStore interface {
	Used(ctx context.Context, key string) (int, error)
	Add(ctx context.Context, key string, n int) (int, error)
}

// MemoryBudget is a BudgetStore for one replica and tests.
type MemoryBudget struct {
	mu sync.Mutex
	m  map[string]int
}

// Used implements BudgetStore.
func (b *MemoryBudget) Used(_ context.Context, key string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[key], nil
}

// Add implements BudgetStore.
func (b *MemoryBudget) Add(_ context.Context, key string, n int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]int{}
	}
	b.m[key] += n
	return b.m[key], nil
}

// KVBudget keeps counts in a JetStream key-value bucket, shared by every
// gateway replica, with compare-and-set updates.
type KVBudget struct {
	KV jetstream.KeyValue
}

// Used implements BudgetStore.
func (b KVBudget) Used(ctx context.Context, key string) (int, error) {
	e, err := b.KV.Get(ctx, kvKey(key))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(e.Value()))
}

// Add implements BudgetStore.
func (b KVBudget) Add(ctx context.Context, key string, n int) (int, error) {
	k := kvKey(key)
	for range 10 {
		e, err := b.KV.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			if _, err := b.KV.Create(ctx, k, []byte(strconv.Itoa(n))); err == nil {
				return n, nil
			}
			continue
		}
		if err != nil {
			return 0, err
		}
		cur, _ := strconv.Atoi(string(e.Value()))
		if _, err := b.KV.Update(ctx, k, []byte(strconv.Itoa(cur+n)), e.Revision()); err == nil {
			return cur + n, nil
		}
	}
	return 0, errors.New("budget update kept conflicting")
}

// kvKey hashes agent/session into a valid key-value key.
func kvKey(k string) string {
	h := sha256.Sum256([]byte(k))
	return "s." + hex.EncodeToString(h[:16])
}
