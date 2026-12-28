package datamcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeData records what reaches the Data API and answers like it.
type fakeData struct {
	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	Method, Path, Auth, Cause string
	Body                      map[string]any
}

func (f *fakeData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	f.mu.Lock()
	f.reqs = append(f.reqs, recorded{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Ce-Causationid"), body})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Header.Get("Authorization") != "Bearer good":
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"denied by rule owner-only"}`))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/search":
		_, _ = w.Write([]byte(`{"documents":[{"path":"events/e1","distance":0.1}],"model":"embeddings"}`))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/query":
		_, _ = w.Write([]byte(`{"documents":[{"path":"events/e1"}]}`))
	default:
		_, _ = w.Write([]byte(`{"path":"` + strings.TrimPrefix(r.URL.Path, "/v1/documents/") + `","version":1}`))
	}
}

func (f *fakeData) last() recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

// headerTransport sets headers on every MCP request, as an agent's MCP
// client sends its bearer token.
type headerTransport struct{ h http.Header }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, data http.Handler, h http.Header) *mcp.ClientSession {
	t.Helper()
	dsrv := httptest.NewServer(data)
	t.Cleanup(dsrv.Close)
	msrv := httptest.NewServer((&Server{DataURL: dsrv.URL, Version: "test"}).Handler())
	t.Cleanup(msrv.Close)
	c := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: msrv.URL, HTTPClient: &http.Client{Transport: headerTransport{h}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func text(r *mcp.CallToolResult) string {
	var s []string
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			s = append(s, tc.Text)
		}
	}
	return strings.Join(s, " ")
}

func TestTools(t *testing.T) {
	f := &fakeData{}
	cs := connect(t, f, http.Header{"Authorization": {"Bearer good"}, "Ce-Causationid": {"ev-1"}})

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ro := map[string]bool{}
	for _, tl := range list.Tools {
		ro[tl.Name] = tl.Annotations != nil && tl.Annotations.ReadOnlyHint
	}
	want := map[string]bool{"data_get": true, "data_query": true, "data_search": true, "data_aggregate": true, "data_create": false, "data_update": false}
	if len(ro) != len(want) {
		t.Fatalf("tools %v, want %v", ro, want)
	}
	for n, w := range want {
		if got, ok := ro[n]; !ok || got != w {
			t.Errorf("%s: listed %v readOnly %v, want readOnly %v", n, ok, got, w)
		}
	}

	cases := []struct {
		tool       string
		args       map[string]any
		method     string
		path       string
		body       map[string]any
		structured string
	}{
		{"data_get", map[string]any{"path": "events/e1"}, "GET", "/v1/documents/events/e1?consistency=strong", nil, "events/e1"},
		{"data_query", map[string]any{"collection": "events", "where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}, "limit": 5},
			"POST", "/v1/query", map[string]any{"collection": "events", "where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}, "limit": float64(5), "consistency": "strong"}, ""},
		{"data_search", map[string]any{"collection": "events", "text": "jazz by the river", "limit": 3},
			"POST", "/v1/search", map[string]any{"collection": "events", "text": "jazz by the river", "limit": float64(3)}, "events/e1"},
		{"data_create", map[string]any{"collection": "events", "id": "e2", "data": map[string]any{"title": "Jazz"}},
			"POST", "/v1/documents/events/e2", map[string]any{"title": "Jazz"}, "events/e2"},
		{"data_update", map[string]any{"path": "events/e2", "fields": map[string]any{"title": "Blues", "status": "ok"}},
			"PATCH", "/v1/documents/events/e2?updateMask=status%2Ctitle", map[string]any{"title": "Blues", "status": "ok"}, "events/e2"},
	}
	for _, c := range cases {
		res := call(t, cs, c.tool, c.args)
		if res.IsError {
			t.Fatalf("%s: error result %s", c.tool, text(res))
		}
		got := f.last()
		if got.Method != c.method || got.Path != c.path {
			t.Errorf("%s: Data API got %s %s, want %s %s", c.tool, got.Method, got.Path, c.method, c.path)
		}
		if got.Auth != "Bearer good" || got.Cause != "ev-1" {
			t.Errorf("%s: forwarded auth %q cause %q", c.tool, got.Auth, got.Cause)
		}
		gb, _ := json.Marshal(got.Body)
		wb, _ := json.Marshal(c.body)
		if string(gb) != string(wb) {
			t.Errorf("%s: body %s, want %s", c.tool, gb, wb)
		}
		if c.structured != "" {
			sc, _ := json.Marshal(res.StructuredContent)
			if !strings.Contains(string(sc), c.structured) {
				t.Errorf("%s: structured content %s", c.tool, sc)
			}
		}
	}

	// Without an id, create picks a new one each time.
	call(t, cs, "data_create", map[string]any{"collection": "events", "data": map[string]any{}})
	a := f.last().Path
	call(t, cs, "data_create", map[string]any{"collection": "events", "data": map[string]any{}})
	if b := f.last().Path; a == b || !strings.HasPrefix(a, "/v1/documents/events/") {
		t.Errorf("generated ids %s and %s", a, b)
	}
}

func TestRefusals(t *testing.T) {
	f := &fakeData{}
	cs := connect(t, f, http.Header{"Authorization": {"Bearer other"}})
	res := call(t, cs, "data_get", map[string]any{"path": "events/e1"})
	if !res.IsError || !strings.Contains(text(res), "403") || !strings.Contains(text(res), "owner-only") {
		t.Fatalf("denied call: isError %v, %q", res.IsError, text(res))
	}
	n := len(f.reqs)
	for _, args := range []map[string]any{{"path": "events"}, {"path": "events/../secrets/x"}, {"path": "/events/e1"}} {
		if res := call(t, cs, "data_get", args); !res.IsError {
			t.Errorf("path %v accepted", args["path"])
		}
	}
	if res := call(t, cs, "data_update", map[string]any{"path": "events/e1", "fields": map[string]any{}}); !res.IsError {
		t.Error("empty update accepted")
	}
	for _, args := range []map[string]any{{"collection": "events", "text": "  "}, {"text": "jazz"}} {
		if res := call(t, cs, "data_search", args); !res.IsError {
			t.Errorf("search %v accepted", args)
		}
	}
	if len(f.reqs) != n {
		t.Errorf("bad input reached the Data API: %v", f.reqs[n:])
	}
}
