package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Credentials authenticates a request as the agent. Authority comes only
// from the credential, never from anything the model reads.
type Credentials interface {
	// Apply sets the agent's credential on r.
	Apply(r *http.Request)
}

// TokenSource gets the agent's credential for one session.
type TokenSource interface {
	// For returns credentials for a session started by trigger. For an
	// onBehalfOf agent they carry the authority of the person who caused
	// the trigger, narrowed to the agent's grant; for a self agent, the
	// agent's own.
	For(ctx context.Context, trigger *event.Event, onBehalfOf bool) (Credentials, error)
}

// Bearer is a bearer token.
type Bearer string

// Apply implements Credentials.
func (b Bearer) Apply(r *http.Request) { r.Header.Set("Authorization", "Bearer "+string(b)) }

// APIError is a non-2xx answer from a platform API.
type APIError struct {
	Status int
	Msg    string
	// Scope is the model gateway's: "task" when a swarm task's cap, not
	// the session's budget, refused the call.
	Scope string
}

func (e *APIError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Msg) }

// StatusOf returns the HTTP status of an APIError, or 0.
func StatusOf(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// ScopeOf returns the scope of an APIError, or "".
func ScopeOf(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Scope
	}
	return ""
}

type httpClient struct {
	base  string
	http  *http.Client
	creds Credentials
	cause *dataapi.Cause
	// ifMatch, when set, makes the write conditional on this version.
	ifMatch string
}

func (c httpClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.creds != nil {
		c.creds.Apply(req)
	}
	if c.cause != nil {
		c.cause.SetHeaders(req.Header)
	}
	if c.ifMatch != "" {
		req.Header.Set("If-Match", c.ifMatch)
	}
	hc := c.http
	if hc == nil {
		hc = tracedClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if res.StatusCode >= 300 {
		var e struct{ Error, Scope string }
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = http.StatusText(res.StatusCode)
		}
		return &APIError{Status: res.StatusCode, Msg: e.Error, Scope: e.Scope}
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Gateway calls the model gateway.
type Gateway struct {
	URL  string
	HTTP *http.Client
}

// Complete asks for the next turn.
func (g Gateway) Complete(ctx context.Context, creds Credentials, r modelgw.Request) (modelgw.Response, error) {
	var res modelgw.Response
	err := httpClient{base: g.URL, http: g.HTTP, creds: creds}.do(ctx, http.MethodPost, "/v1/complete", r, &res)
	return res, err
}

// ModelClient is what the runtime needs from the gateway.
type ModelClient interface {
	Complete(ctx context.Context, creds Credentials, r modelgw.Request) (modelgw.Response, error)
}

// tracedClient carries the session's trace to the platform APIs, so a
// trace runs from the triggering write through the agent's own writes.
var tracedClient = &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
