package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Client calls a remote flyerbase-rules service. It has the same Evaluate
// and Plan methods as *Engine, so enforcement points can use either.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// Evaluate implements the enforcement point side of the decision API.
func (c *Client) Evaluate(ctx context.Context, r Request) (Decision, error) {
	var out authzenResponse
	if err := c.post(ctx, "/access/v1/evaluation", toWire(r), &out); err != nil {
		return Decision{}, err
	}
	ds := []Decision{out.toDecision()}
	if ds[0].Shadow != nil {
		c.shadowAll(ctx, []Request{r}, ds)
	}
	return ds[0], nil
}

// A batch stays well below the service's body limit, also of a service from
// before it was raised, and short enough for the client's timeout. A page of
// 1000 small documents, the largest there is, takes four.
const (
	maxBatch      = 250
	maxBatchBytes = 1 << 19
)

// EvaluateAll is Evaluate for several requests, answered in order, with as
// few calls as their size allows.
func (c *Client) EvaluateAll(ctx context.Context, rs []Request) ([]Decision, error) {
	out := make([]Decision, 0, len(rs))
	var part []json.RawMessage
	size := 0
	send := func() error {
		if len(part) == 0 {
			return nil
		}
		var res struct {
			Evaluations []authzenResponse `json:"evaluations"`
		}
		if err := c.post(ctx, "/access/v1/evaluations", map[string]any{"evaluations": part}, &res); err != nil {
			return err
		}
		if len(res.Evaluations) != len(part) {
			return fmt.Errorf("rules service: %d answers to %d requests", len(res.Evaluations), len(part))
		}
		for _, r := range res.Evaluations {
			out = append(out, r.toDecision())
		}
		part, size = nil, 0
		return nil
	}
	for _, r := range rs {
		body, err := json.Marshal(toWire(r))
		if err != nil {
			return nil, err
		}
		if len(part) == maxBatch || size+len(body) > maxBatchBytes {
			if err := send(); err != nil {
				return nil, err
			}
		}
		// One that is too large for a batch goes alone, as it always did.
		if len(body) > maxBatchBytes {
			d, err := c.Evaluate(ctx, r)
			if err != nil {
				return nil, err
			}
			out = append(out, d)
			continue
		}
		part, size = append(part, body), size+len(body)
	}
	if err := send(); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(out, func(d Decision) bool { return d.Shadow != nil }) {
		c.shadowAll(ctx, rs, out)
	}
	return out, nil
}

func toWire(r Request) authzenRequest {
	return authzenRequest{
		Subject: r.Subject, Action: struct{ Name string }{r.Action},
		Resource: r.Resource, Context: r.Context, Entities: r.Entities, At: r.At, Manifest: r.Manifest, Shadows: r.Shadows || r.Reshape != nil, Lookup: r.Lookup,
	}
}

func (r authzenResponse) toDecision() Decision {
	return Decision{
		Allow: r.Decision, ID: r.Context.ID, Revision: r.Context.Revision,
		Reasons: r.Context.Reasons, Errors: r.Context.Errors,
		Took:   time.Duration(r.Context.TookUS) * time.Microsecond,
		Shadow: r.Context.Shadow,
	}
}

// Plan calls the plan endpoint; see Engine.Plan.
func (c *Client) Plan(ctx context.Context, r PlanRequest) (Plan, error) {
	var out Plan
	err := c.post(ctx, "/access/v1/plan", r, &out)
	return out, err
}

// Manifest asks for a ruleset's manifest; see Engine.Manifest. A service that
// doesn't know of manifests has none.
func (c *Client) Manifest(ctx context.Context, id string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/access/v1/manifest?id="+url.QueryEscape(id), nil)
	if err != nil {
		return nil, "", err
	}
	res, err := c.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotFound {
		return nil, "", ErrNoManifest
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("rules service: %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, "", err
	}
	got := res.Header.Get(manifestHeader)
	if got != ManifestID(b) || id != "" && got != id {
		return nil, "", fmt.Errorf("rules service: the manifest isn't the one it says it is (%s)", got)
	}
	return b, got, nil
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 2 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusBadRequest {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("%w: %s", ErrBadInput, bytes.TrimSpace(msg))
	}
	if want := res.Header.Get(manifestHeader); res.StatusCode == http.StatusConflict && want != "" {
		return &ManifestError{Want: want}
	}
	if res.StatusCode == http.StatusServiceUnavailable {
		return fmt.Errorf("rules service: %w", ErrUnavailable)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("rules service: %s", res.Status)
	}
	return event.Decode(json.NewDecoder(res.Body), out)
}
