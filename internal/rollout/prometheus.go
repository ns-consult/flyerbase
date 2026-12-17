package rollout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Prometheus answers checks with instant queries against the Prometheus HTTP
// API (/api/v1/query). The query must return one scalar or a vector with at
// most one sample; an empty vector is "no data".
type Prometheus struct {
	URL    string // e.g. http://prometheus.monitoring:9090
	Client *http.Client
}

// Value implements Metrics.
func (p Prometheus) Value(ctx context.Context, query string) (float64, bool, error) {
	u := strings.TrimSuffix(p.URL, "/") + "/api/v1/query?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false, err
	}
	cl := p.Client
	if cl == nil {
		cl = http.DefaultClient
	}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, false, err
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, false, fmt.Errorf("prometheus: %s: %w", resp.Status, err)
	}
	if out.Status != "success" {
		return 0, false, fmt.Errorf("prometheus: %s", out.Error)
	}
	var sample []any
	switch out.Data.ResultType {
	case "scalar":
		if err := json.Unmarshal(out.Data.Result, &sample); err != nil {
			return 0, false, err
		}
	case "vector":
		var vec []struct {
			Value []any `json:"value"`
		}
		if err := json.Unmarshal(out.Data.Result, &vec); err != nil {
			return 0, false, err
		}
		switch len(vec) {
		case 0:
			return 0, false, nil
		case 1:
			sample = vec[0].Value
		default:
			return 0, false, fmt.Errorf("prometheus: query returned %d series, want 1", len(vec))
		}
	default:
		return 0, false, fmt.Errorf("prometheus: unsupported result type %q", out.Data.ResultType)
	}
	if len(sample) != 2 {
		return 0, false, fmt.Errorf("prometheus: malformed sample")
	}
	s, _ := sample[1].(string)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false, fmt.Errorf("prometheus: value %q: %w", s, err)
	}
	if v != v { // NaN, e.g. 0/0 when there is no traffic
		return 0, false, nil
	}
	return v, true, nil
}
