package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// RunPath is the executor's endpoint: POST a Program, get a Result.
// Status 400 means the executor refused the program (ErrInvalid).
const RunPath = "/v1/run"

// Executor is a Backend that sends each program to one executor over
// HTTP. In a cluster the Agent Sandbox backend uses it for the pod it
// claimed. On its own it serves local development, where the executor is
// not isolated.
type Executor struct {
	// URL is the executor's base URL, such as http://10.0.0.7:8888.
	URL string
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
}

// Run implements Backend.
func (e Executor) Run(ctx context.Context, p Program) (Result, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.URL, "/")+RunPath, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := e.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("executor: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	// Two capped streams plus JSON escaping fit well inside this.
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(16*p.MaxOutput+64<<10)))
	if err != nil {
		return Result{}, fmt.Errorf("executor: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = http.StatusText(res.StatusCode)
		}
		if res.StatusCode == http.StatusBadRequest {
			return Result{}, invalid("%s", e.Error)
		}
		return Result{}, fmt.Errorf("executor: %d: %s", res.StatusCode, e.Error)
	}
	var out Result
	if err := json.Unmarshal(raw, &out); err != nil {
		return Result{}, fmt.Errorf("executor answer: %w", err)
	}
	return out, nil
}
