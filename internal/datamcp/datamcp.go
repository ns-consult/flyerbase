// Package datamcp serves the platform data tools over MCP (streamable
// HTTP), so agents not built on the Flyerbase runtime get the same tools
// as spec.tools platform grants: data_get, data_query, data_create and
// data_update. Every call goes to the Data API with the MCP request's own
// credentials, so the Data API's rules decide it exactly as for any other
// caller. See docs/agents.md, "MCP tools".
package datamcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Server serves the data tools for one env's Data API.
type Server struct {
	// DataURL is the Data API base URL, such as http://flyerbase-data:8080.
	DataURL string
	// HTTP is the client for Data API calls; nil means http.DefaultClient.
	HTTP *http.Client
	// Version is reported to MCP clients.
	Version string
}

// forwarded are the request headers a tool call passes on to the Data
// API: the caller's credentials and the cause of its writes.
var forwarded = []string{"Authorization", caller.PayloadHeader,
	dataapi.HeaderCorrelation, dataapi.HeaderCausation, dataapi.HeaderHops, dataapi.HeaderTaint, dataapi.HeaderApproval}

// Handler serves MCP. It is stateless: each request carries its own
// credentials, and no session outlives it.
func (s *Server) Handler() http.Handler {
	srv := s.mcpServer()
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

// Doc is a Data API answer: a document, or the result of a query.
type Doc = map[string]any

// GetIn reads one document.
type GetIn struct {
	Path string `json:"path" jsonschema:"document path, such as events/abc"`
}

// Filter is one query condition.
type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op" jsonschema:"one of ==, !=, <, <=, >, >=, in, not-in, array-contains, array-contains-any"`
	Value any    `json:"value"`
}

// QueryIn queries one collection.
type QueryIn struct {
	Collection string   `json:"collection"`
	Where      []Filter `json:"where,omitempty"`
	OrderBy    []Order  `json:"orderBy,omitempty"`
	Limit      int      `json:"limit,omitempty"`
}

// strongQuery is the Data API query body for QueryIn. The data tools read
// strongly: an agent is usually handed a document by an event or by another
// agent's write a moment ago, and an eventual read could miss it while the
// projection catches up. A strong read costs one stream info call per
// shard plus the wait (see docs/consistency.md).
type strongQuery struct {
	QueryIn
	Consistency string `json:"consistency"`
}

// Order sorts query results.
type Order struct {
	Field     string `json:"field"`
	Direction string `json:"direction,omitempty" jsonschema:"asc (default) or desc"`
}

// SearchIn finds documents by meaning (POST /v1/search).
type SearchIn struct {
	Collection string `json:"collection"`
	Text       string `json:"text" jsonschema:"what to look for, in words"`
	Limit      int    `json:"limit,omitempty" jsonschema:"at most 50; default 10"`
}

// AggregateIn counts documents and computes sums and averages over a collection
// (POST /v1/aggregate).
type AggregateIn struct {
	Collection string   `json:"collection" jsonschema:"collection or subcollection path"`
	Where      []Filter `json:"where,omitempty" jsonschema:"filter conditions, as in data_query"`
	Count      bool     `json:"count,omitempty" jsonschema:"whether to return the matching document count"`
	Sum        []string `json:"sum,omitempty" jsonschema:"field names to sum"`
	Average    []string `json:"average,omitempty" jsonschema:"field names to average"`
}

// strongAggregate is the Data API POST /v1/aggregate body for AggregateIn.
type strongAggregate struct {
	Collection   string              `json:"collection"`
	Where        []Filter            `json:"where,omitempty"`
	Aggregations []query.Aggregation `json:"aggregations"`
	Consistency  string              `json:"consistency"`
}

// CreateIn creates a document.
type CreateIn struct {
	Collection string         `json:"collection"`
	ID         string         `json:"id,omitempty" jsonschema:"document id; send the same id when retrying so the write happens once. Empty: a new random id"`
	Data       map[string]any `json:"data"`
	// Types is described by dataapi.TypesHelp.
	Types map[string]string `json:"types,omitempty"`
}

// UpdateIn sets fields on an existing document.
type UpdateIn struct {
	Path   string         `json:"path"`
	Fields map[string]any `json:"fields" jsonschema:"only these fields change"`
	// Types is described by dataapi.TypesHelp.
	Types map[string]string `json:"types,omitempty"`
}

func (s *Server) mcpServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "flyerbase-data", Version: s.Version}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{Name: "data_get", Description: "Read one document by path, such as events/abc. Sees every write committed before the call.", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, in GetIn) (*mcp.CallToolResult, Doc, error) {
			if err := docPath(in.Path); err != nil {
				return nil, nil, err
			}
			out, err := s.call(ctx, req, http.MethodGet, "/v1/documents/"+in.Path+"?consistency=strong", nil)
			return nil, out, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "data_query", Description: "Query one collection. Returns the matching documents, including every write committed before the call.", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, in QueryIn) (*mcp.CallToolResult, Doc, error) {
			if in.Collection == "" {
				return nil, nil, fmt.Errorf("collection is required")
			}
			out, err := s.call(ctx, req, http.MethodPost, "/v1/query", strongQuery{in, dataapi.ConsistencyStrong})
			return nil, out, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "data_search", Description: "Find the documents of a collection closest in meaning to a text, closest first, each with its distance. Needs a vector index for the collection.", Annotations: ro},
		func(ctx context.Context, req *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, Doc, error) {
			if in.Collection == "" || strings.TrimSpace(in.Text) == "" {
				return nil, nil, fmt.Errorf("collection and text are required")
			}
			out, err := s.call(ctx, req, http.MethodPost, "/v1/search", in)
			return nil, out, err
		})
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "data_aggregate",
		Description: "Count documents and compute sums and averages over a collection (1 to 5 numbers per call), seeing every write committed before the call. A sum or average looks only at documents that have the field, and a count in the same call counts only those documents too.",
		Annotations: ro,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in AggregateIn) (*mcp.CallToolResult, Doc, error) {
		out, err := s.aggregate(ctx, req, in)
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "data_create", Description: "Create a document in a collection. Returns it, with its path. types names " + dataapi.TypesHelp},
		func(ctx context.Context, req *mcp.CallToolRequest, in CreateIn) (*mcp.CallToolResult, Doc, error) {
			id := in.ID
			if id == "" {
				id = newID()
			}
			p := in.Collection + "/" + id
			if err := docPath(p); err != nil {
				return nil, nil, err
			}
			if len(in.Types) > 0 {
				out, err := s.one(ctx, req, dataapi.TypedWrite("create", p, in.Data, in.Types, nil))
				return nil, out, err
			}
			out, err := s.call(ctx, req, http.MethodPost, "/v1/documents/"+p, in.Data)
			return nil, out, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "data_update", Description: "Set fields on an existing document. Only the fields given change. types names " + dataapi.TypesHelp},
		func(ctx context.Context, req *mcp.CallToolRequest, in UpdateIn) (*mcp.CallToolResult, Doc, error) {
			if err := docPath(in.Path); err != nil {
				return nil, nil, err
			}
			if len(in.Fields) == 0 {
				return nil, nil, fmt.Errorf("fields is empty")
			}
			mask := make([]string, 0, len(in.Fields))
			for f := range in.Fields {
				mask = append(mask, f)
			}
			slices.Sort(mask)
			if len(in.Types) > 0 {
				out, err := s.one(ctx, req, dataapi.TypedWrite("update", in.Path, in.Fields, in.Types, mask))
				return nil, out, err
			}
			out, err := s.call(ctx, req, http.MethodPatch,
				"/v1/documents/"+in.Path+"?updateMask="+url.QueryEscape(strings.Join(mask, ",")), in.Fields)
			return nil, out, err
		})
	return srv
}

func (s *Server) aggregate(ctx context.Context, req *mcp.CallToolRequest, in AggregateIn) (Doc, error) {
	if in.Collection == "" {
		return nil, fmt.Errorf("collection is required")
	}
	total := len(in.Sum) + len(in.Average)
	if in.Count {
		total++
	}
	if total == 0 || total > query.MaxAggregations {
		return nil, fmt.Errorf("request 1 to %d aggregations (got %d)", query.MaxAggregations, total)
	}
	aggs := make([]query.Aggregation, 0, total)
	if in.Count {
		aggs = append(aggs, query.Aggregation{Alias: "c", Op: query.AggCount})
	}
	seenSum := make(map[string]bool, len(in.Sum))
	for i, f := range in.Sum {
		if f == "" {
			return nil, fmt.Errorf("sum field name is empty")
		}
		if seenSum[f] {
			return nil, fmt.Errorf("duplicate sum field %q", f)
		}
		seenSum[f] = true
		aggs = append(aggs, query.Aggregation{Alias: fmt.Sprintf("s%d", i), Op: query.AggSum, Field: f})
	}
	seenAvg := make(map[string]bool, len(in.Average))
	for i, f := range in.Average {
		if f == "" {
			return nil, fmt.Errorf("average field name is empty")
		}
		if seenAvg[f] {
			return nil, fmt.Errorf("duplicate average field %q", f)
		}
		seenAvg[f] = true
		aggs = append(aggs, query.Aggregation{Alias: fmt.Sprintf("a%d", i), Op: query.AggAvg, Field: f})
	}

	rawOut, err := s.call(ctx, req, http.MethodPost, "/v1/aggregate", strongAggregate{
		Collection:   in.Collection,
		Where:        in.Where,
		Aggregations: aggs,
		Consistency:  dataapi.ConsistencyStrong,
	})
	if err != nil {
		return nil, err
	}
	result, ok := rawOut["result"].(map[string]any)
	if !ok || result == nil {
		return nil, fmt.Errorf("data api answer: missing result object")
	}

	out := Doc{}
	if in.Count {
		v, ok := result["c"]
		if !ok {
			return nil, fmt.Errorf("data api answer: missing count result")
		}
		if _, isNum := v.(float64); !isNum {
			return nil, fmt.Errorf("data api answer: count result is not a number")
		}
		out["count"] = v
	}
	if len(in.Sum) > 0 {
		sums := make(map[string]any, len(in.Sum))
		for i, f := range in.Sum {
			v, ok := result[fmt.Sprintf("s%d", i)]
			if !ok {
				return nil, fmt.Errorf("data api answer: missing sum result for %q", f)
			}
			if _, isNum := v.(float64); !isNum {
				return nil, fmt.Errorf("data api answer: sum result for %q is not a number", f)
			}
			sums[f] = v
		}
		out["sum"] = sums
	}
	if len(in.Average) > 0 {
		avgs := make(map[string]any, len(in.Average))
		for i, f := range in.Average {
			v, ok := result[fmt.Sprintf("a%d", i)]
			if !ok {
				return nil, fmt.Errorf("data api answer: missing average result for %q", f)
			}
			if v != nil {
				if _, isNum := v.(float64); !isNum {
					return nil, fmt.Errorf("data api answer: average result for %q is not a number or null", f)
				}
			}
			avgs[f] = v
		}
		out["average"] = avgs
	}
	return out, nil
}

// docPath checks a document path: collection/id pairs, no empty or
// relative segments.
func docPath(p string) error {
	segs := strings.Split(p, "/")
	if len(segs) < 2 || len(segs)%2 != 0 {
		return fmt.Errorf("path %q is not a document path (collection/id)", p)
	}
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return fmt.Errorf("path %q has an empty or relative segment", p)
		}
	}
	return nil
}

func newID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Error is a refused Data API call, returned to the MCP client as an
// error result with the status and the Data API's reason.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return fmt.Sprintf("data api: %d: %s", e.Status, e.Msg) }

// one sends a batch of one write and returns that write's result.
func (s *Server) one(ctx context.Context, req *mcp.CallToolRequest, batch any) (Doc, error) {
	out, err := s.call(ctx, req, http.MethodPost, "/v1/batch", batch)
	if err != nil {
		return nil, err
	}
	writes, _ := out["writes"].([]any)
	if len(writes) != 1 {
		return nil, fmt.Errorf("data api answer: %d results for one write", len(writes))
	}
	w, _ := writes[0].(map[string]any)
	return w, nil
}

func (s *Server) call(ctx context.Context, req *mcp.CallToolRequest, method, path string, in any) (Doc, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.DataURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if req.Extra != nil {
		for _, k := range forwarded {
			if v := req.Extra.Header.Get(k); v != "" {
				r.Header.Set(k, v)
			}
		}
	}
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = http.StatusText(res.StatusCode)
		}
		return nil, &Error{Status: res.StatusCode, Msg: e.Error}
	}
	var out Doc
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("data api answer: %w", err)
		}
	}
	return out, nil
}
