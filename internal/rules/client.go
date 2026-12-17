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
// method as *Engine, so enforcement points can use either.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// Evaluate implements the enforcement point side of the decision API.
func (c *Client) Evaluate(ctx context.Context, r Request) (Decision, error) {
	body, err := json.Marshal(authzenRequest{
		Subject: r.Subject, Action: struct{ Name string }{r.Action},
		Resource: r.Resource, Context: r.Context, Entities: r.Entities,
	})
	if err != nil {
		return Decision{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/access/v1/evaluation", bytes.NewReader(body))
	if err != nil {
		return Decision{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second, Transport: otelhttp.NewTransport(http.DefaultTransport)}
	}
	res, err := hc.Do(req)
	if err != nil {
		return Decision{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusBadRequest {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return Decision{}, fmt.Errorf("%w: %s", ErrBadInput, bytes.TrimSpace(msg))
	}
	if res.StatusCode != http.StatusOK {
		return Decision{}, fmt.Errorf("rules service: %s", res.Status)
	}
	var out authzenResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return Decision{}, err
	}
	return Decision{
		Allow: out.Decision, ID: out.Context.ID, Revision: out.Context.Revision,
		Reasons: out.Context.Reasons, Errors: out.Context.Errors,
		Took: time.Duration(out.Context.TookUS) * time.Microsecond,
	}, nil
}
