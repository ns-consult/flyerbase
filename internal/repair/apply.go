package repair

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

func sortStrings(s []string) { sort.Strings(s) }

// Applier sends corrections to the Data API.
type Applier struct {
	// DataURL is the Data API base URL, such as http://flyerbase-data.
	DataURL string
	// Token is the bearer token of the operator running the repair.
	Token  string
	Client *http.Client
}

// Result is what happened to one correction.
type Result struct {
	Correction
	// Status is "applied", "conflict" (the document changed since: a human
	// looks) or "failed".
	Status  string `json:"status"`
	Version uint64 `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Apply sends every correction, each with If-Match, as caused by the bad
// event it corrects, so the log records why it was written.
func (a Applier) Apply(ctx context.Context, cs []Correction) []Result {
	out := make([]Result, 0, len(cs))
	for _, c := range cs {
		out = append(out, a.apply(ctx, c))
	}
	return out
}

func (a Applier) apply(ctx context.Context, c Correction) Result {
	r := Result{Correction: c}
	segs := strings.Split(c.Path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	method, path := c.Method, "/v1/documents/"+strings.Join(segs, "/")
	var body io.Reader
	if c.Method == http.MethodPut {
		var send any = c.Body
		if len(c.Types) > 0 {
			// Only a batch says what types its values have. This one has a single write.
			method, path = http.MethodPost, "/v1/batch"
			send = map[string]any{"writes": []any{map[string]any{
				"op": "set", "path": c.Path, "data": c.Body, "types": c.Types, "ifVersion": c.IfMatch,
			}}}
		}
		b, err := json.Marshal(send)
		if err != nil {
			r.Status, r.Error = "failed", err.Error()
			return r
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(a.DataURL, "/")+path, body)
	if err != nil {
		r.Status, r.Error = "failed", err.Error()
		return r
	}
	req.Header.Set("Content-Type", "application/json")
	if method == c.Method {
		req.Header.Set("If-Match", strconv.Quote(strconv.FormatUint(c.IfMatch, 10)))
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	causedBy := c.BadEvent
	if causedBy == "" {
		causedBy = c.Cause
	}
	dataapi.Cause{CorrelationID: c.CorrelationID, CausationID: causedBy, Hops: c.Hops}.SetHeaders(req.Header)
	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		r.Status, r.Error = "failed", err.Error()
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode < 300:
		r.Status = "applied"
		var res struct {
			Version json.Number `json:"version"`
			Writes  []struct {
				Version json.Number `json:"version"`
			} `json:"writes"`
		}
		if json.Unmarshal(raw, &res) == nil {
			if len(res.Writes) == 1 {
				res.Version = res.Writes[0].Version
			}
			v, _ := strconv.ParseUint(res.Version.String(), 10, 64)
			r.Version = v
		}
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
		r.Status, r.Error = "conflict", "the document changed since the bad revision wrote it"
	default:
		r.Status, r.Error = "failed", fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return r
}
