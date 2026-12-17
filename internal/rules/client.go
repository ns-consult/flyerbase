package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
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
	err := c.post(ctx, "/access/v1/evaluation", authzenRequest{
		Subject: r.Subject, Action: struct{ Name string }{r.Action},
		Resource: r.Resource, Context: r.Context, Entities: r.Entities,
	}, &out)
	if err != nil {
		return Decision{}, err
	}
	return Decision{
		Allow: out.Decision, ID: out.Context.ID, Revision: out.Context.Revision,
		Reasons: out.Context.Reasons, Errors: out.Context.Errors,
		Took: time.Duration(out.Context.TookUS) * time.Microsecond,
	}, nil
}

// Plan calls the plan endpoint; see Engine.Plan.
func (c *Client) Plan(ctx context.Context, r PlanRequest) (Plan, error) {
	var out Plan
	err := c.post(ctx, "/access/v1/plan", r, &out)
	return out, err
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
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusBadRequest {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("%w: %s", ErrBadInput, bytes.TrimSpace(msg))
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("rules service: %s", res.Status)
	}
	return json.NewDecoder(res.Body).Decode(out)
}
