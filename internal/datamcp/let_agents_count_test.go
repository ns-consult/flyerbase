package datamcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// countDocsAPI is a stand-in for the Data API's /v1/aggregate endpoint.
type countDocsAPI struct {
	mu      sync.Mutex
	reqs    []countDocsReq
	handler func(w http.ResponseWriter, r *http.Request, body map[string]any)
}

type countDocsReq struct {
	Method  string
	Path    string
	Headers http.Header
	Body    map[string]any
}

func (a *countDocsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	a.mu.Lock()
	a.reqs = append(a.reqs, countDocsReq{
		Method:  r.Method,
		Path:    r.URL.RequestURI(),
		Headers: r.Header.Clone(),
		Body:    body,
	})
	h := a.handler
	a.mu.Unlock()
	if h != nil {
		h(w, r, body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || r.URL.Path != "/v1/aggregate" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
		return
	}
	res := countDocsAnswer(body, 1, map[string]float64{}, map[string]any{})
	_ = json.NewEncoder(w).Encode(res)
}

func (a *countDocsAPI) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.reqs)
}

func (a *countDocsAPI) last() countDocsReq {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reqs[len(a.reqs)-1]
}

// countDocsAgg is one aggregation entry as POST /v1/aggregate receives it.
type countDocsAgg struct {
	Alias string `json:"alias"`
	Op    string `json:"op"`
	Field string `json:"field"`
}

func countDocsParseAggs(body map[string]any) ([]countDocsAgg, error) {
	raw, err := json.Marshal(body["aggregations"])
	if err != nil {
		return nil, err
	}
	var aggs []countDocsAgg
	if err := json.Unmarshal(raw, &aggs); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range aggs {
		if aggs[i].Alias == "" {
			aggs[i].Alias = fmt.Sprintf("aggregate_%d", i)
		}
		if seen[aggs[i].Alias] {
			return nil, fmt.Errorf("duplicate alias %q", aggs[i].Alias)
		}
		seen[aggs[i].Alias] = true
	}
	return aggs, nil
}

// countDocsAnswer builds a /v1/aggregate JSON answer honoring whatever aliases
// the client sent (or default aggregate_i aliases).
func countDocsAnswer(body map[string]any, n int64, sums map[string]float64, avgs map[string]any) map[string]any {
	aggs, err := countDocsParseAggs(body)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	result := map[string]any{}
	for _, agg := range aggs {
		switch agg.Op {
		case "count":
			result[agg.Alias] = n
		case "sum":
			result[agg.Alias] = sums[agg.Field]
		case "avg":
			if v, ok := avgs[agg.Field]; ok {
				result[agg.Alias] = v
			} else {
				result[agg.Alias] = nil
			}
		}
	}
	return map[string]any{"result": result, "readAt": 7}
}

func countDocsConnect(t *testing.T, dataURL string, h http.Header) *mcp.ClientSession {
	t.Helper()
	msrv := httptest.NewServer((&Server{DataURL: dataURL, Version: "test"}).Handler())
	t.Cleanup(msrv.Close)
	c := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   msrv.URL,
		HTTPClient: &http.Client{Transport: headerTransport{h}, Timeout: 10 * time.Second},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func countDocsCall(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

func countDocsDecode(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	var raw []byte
	var err error
	if res.StructuredContent != nil {
		raw, err = json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("marshal structured content: %v", err)
		}
	} else {
		raw = []byte(countDocsText(res))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode tool result %q: %v", string(raw), err)
	}
	return out
}

func countDocsWord(prefix string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 5+rand.IntN(4))
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return prefix + string(b)
}

func countDocsText(r *mcp.CallToolResult) string {
	if r == nil {
		return ""
	}
	return text(r)
}

func countDocsExpectError(t *testing.T, cs *mcp.ClientSession, args any) string {
	t.Helper()
	res, err := countDocsCall(t, cs, "data_aggregate", args)
	if err != nil {
		return err.Error()
	}
	if !res.IsError {
		t.Fatalf("data_aggregate(%v) succeeded with %q, want error", args, countDocsText(res))
	}
	return countDocsText(res)
}

func TestCountDocsToolListed(t *testing.T) {
	api := &countDocsAPI{}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)
	cs := countDocsConnect(t, dsrv.URL, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var agg *mcp.Tool
	seen := map[string]bool{}
	for _, tl := range list.Tools {
		seen[tl.Name] = tl.Annotations != nil && tl.Annotations.ReadOnlyHint
		if tl.Name == "data_aggregate" {
			agg = tl
		}
	}
	if agg == nil {
		t.Fatalf("data_aggregate is not listed; got %v", seen)
	}
	if agg.Annotations == nil || !agg.Annotations.ReadOnlyHint {
		t.Errorf("data_aggregate must be marked read-only (ReadOnlyHint: true), got %+v", agg.Annotations)
	}
	desc := strings.ToLower(agg.Description)
	if !strings.Contains(desc, "count") || !strings.Contains(desc, "field") ||
		(!strings.Contains(desc, "sum") && !strings.Contains(desc, "average")) ||
		(!strings.Contains(desc, "only") && !strings.Contains(desc, "have") && !strings.Contains(desc, "missing") && !strings.Contains(desc, "present")) {
		t.Errorf("data_aggregate description should explain that sum/average and any count beside them look only at documents that have the field; got %q", agg.Description)
	}
	for name, wantRO := range map[string]bool{
		"data_get": true, "data_query": true, "data_search": true,
		"data_aggregate": true, "data_create": false, "data_update": false,
	} {
		if gotRO, ok := seen[name]; !ok || gotRO != wantRO {
			t.Errorf("tool %s: listed=%v readOnly=%v, want readOnly=%v", name, ok, gotRO, wantRO)
		}
	}
}

func TestCountDocsCountSumAverage(t *testing.T) {
	coll := countDocsWord("orders_")
	f1, f2 := countDocsWord("total_"), countDocsWord("tax_")
	statusVal := countDocsWord("open_")
	wantCount := int64(3 + rand.IntN(50))
	wantSum1 := -float64(100+rand.IntN(500)) - 0.875
	wantSum2 := float64(10+rand.IntN(90)) + 0.125
	wantAvg1 := float64(20+rand.IntN(80)) + 0.5
	wantAvg2 := float64(5+rand.IntN(20)) + 0.25

	api := &countDocsAPI{
		handler: func(w http.ResponseWriter, r *http.Request, body map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodPost || r.URL.Path != "/v1/aggregate" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"unexpected endpoint"}`))
				return
			}
			res := countDocsAnswer(body, wantCount,
				map[string]float64{f1: wantSum1, f2: wantSum2},
				map[string]any{f1: wantAvg1, f2: wantAvg2},
			)
			_ = json.NewEncoder(w).Encode(res)
		},
	}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)
	cs := countDocsConnect(t, dsrv.URL, nil)

	where := []any{
		map[string]any{"field": "status", "op": "==", "value": statusVal},
		map[string]any{"field": f1, "op": ">=", "value": float64(rand.IntN(80)) + 0.5},
		map[string]any{"field": "region", "op": "in", "value": []any{countDocsWord("north_"), countDocsWord("west_")}},
	}
	cases := []struct {
		name    string
		args    map[string]any
		wantOut map[string]any
		wantN   int
	}{
		{
			name:    "count only",
			args:    map[string]any{"collection": coll, "where": where, "count": true},
			wantOut: map[string]any{"count": float64(wantCount)},
			wantN:   1,
		},
		{
			name:    "sum only",
			args:    map[string]any{"collection": coll, "sum": []any{f1}},
			wantOut: map[string]any{"sum": map[string]any{f1: wantSum1}},
			wantN:   1,
		},
		{
			name:    "average only",
			args:    map[string]any{"collection": coll, "average": []any{f1}},
			wantOut: map[string]any{"average": map[string]any{f1: wantAvg1}},
			wantN:   1,
		},
		{
			name: "all three with same and distinct fields",
			args: map[string]any{
				"collection": coll,
				"where":      where,
				"count":      true,
				"sum":        []any{f1, f2},
				"average":    []any{f1, f2},
			},
			wantOut: map[string]any{
				"count":   float64(wantCount),
				"sum":     map[string]any{f1: wantSum1, f2: wantSum2},
				"average": map[string]any{f1: wantAvg1, f2: wantAvg2},
			},
			wantN: 5,
		},
	}

	for _, tc := range cases {
		res, err := countDocsCall(t, cs, "data_aggregate", tc.args)
		if err != nil {
			t.Fatalf("%s: call error: %v", tc.name, err)
		}
		if res.IsError {
			t.Fatalf("%s: tool error: %s", tc.name, countDocsText(res))
		}
		req := api.last()
		if req.Method != http.MethodPost || req.Path != "/v1/aggregate" {
			t.Errorf("%s: sent %s %s, want POST /v1/aggregate", tc.name, req.Method, req.Path)
		}
		if req.Body["consistency"] != dataapi.ConsistencyStrong {
			t.Errorf("%s: consistency = %v, want %q", tc.name, req.Body["consistency"], dataapi.ConsistencyStrong)
		}
		if req.Body["collection"] != coll {
			t.Errorf("%s: collection = %v, want %q", tc.name, req.Body["collection"], coll)
		}
		if _, hasWhere := tc.args["where"]; hasWhere {
			if !reflect.DeepEqual(req.Body["where"], where) {
				t.Errorf("%s: where = %#v, want %#v", tc.name, req.Body["where"], where)
			}
		}
		aggs, err := countDocsParseAggs(req.Body)
		if err != nil || len(aggs) != tc.wantN {
			t.Errorf("%s: aggregations = %v (err %v), want %d", tc.name, aggs, err, tc.wantN)
		}
		got := countDocsDecode(t, res)
		for _, k := range []string{"count", "sum", "average"} {
			wantV, wantPresent := tc.wantOut[k]
			gotV, gotPresent := got[k]
			if gotPresent != wantPresent {
				t.Errorf("%s: key %q present=%v (%v), want present=%v (%v)", tc.name, k, gotPresent, gotV, wantPresent, wantV)
			} else if wantPresent && !reflect.DeepEqual(gotV, wantV) {
				t.Errorf("%s: key %q = %#v, want %#v", tc.name, k, gotV, wantV)
			}
		}
	}
}

func TestCountDocsZeroAndNullAverage(t *testing.T) {
	coll := countDocsWord("empty_")
	fEmpty, fFull := countDocsWord("empty_"), countDocsWord("full_")
	api := &countDocsAPI{
		handler: func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			res := countDocsAnswer(body, 0,
				map[string]float64{fEmpty: 0},
				map[string]any{fEmpty: nil, fFull: 12.5},
			)
			_ = json.NewEncoder(w).Encode(res)
		},
	}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)
	cs := countDocsConnect(t, dsrv.URL, nil)

	res, err := countDocsCall(t, cs, "data_aggregate", map[string]any{
		"collection": coll,
		"count":      true,
		"sum":        []any{fEmpty},
		"average":    []any{fEmpty, fFull},
	})
	if err != nil || res.IsError {
		t.Fatalf("call failed: err=%v res=%s", err, countDocsText(res))
	}
	got := countDocsDecode(t, res)
	if v, ok := got["count"]; !ok || v != float64(0) {
		t.Errorf("count = %v (present=%v), want 0", v, ok)
	}
	sums, _ := got["sum"].(map[string]any)
	if v, ok := sums[fEmpty]; !ok || v != float64(0) {
		t.Errorf("sum[%s] = %v (present=%v), want 0", fEmpty, v, ok)
	}
	avgs, _ := got["average"].(map[string]any)
	if v, ok := avgs[fEmpty]; !ok || v != nil {
		t.Errorf("average[%s] = %#v (present=%v), want explicit null", fEmpty, v, ok)
	}
	if v, ok := avgs[fFull]; !ok || v != 12.5 {
		t.Errorf("average[%s] = %#v (present=%v), want 12.5", fFull, v, ok)
	}
}

func TestCountDocsLimits(t *testing.T) {
	coll := countDocsWord("lim_")
	api := &countDocsAPI{}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)
	cs := countDocsConnect(t, dsrv.URL, nil)

	// Zero requested numbers must fail before anything is sent.
	for _, args := range []map[string]any{
		{"collection": coll},
		{"collection": coll, "count": false},
		{"collection": coll, "count": false, "sum": []any{}, "average": []any{}},
	} {
		before := api.count()
		countDocsExpectError(t, cs, args)
		if api.count() != before {
			t.Errorf("zero aggregations %v sent a request to Data API", args)
		}
	}

	// Six requested numbers must fail before anything is sent.
	f := make([]any, 6)
	for i := range f {
		f[i] = countDocsWord("f" + strconv.Itoa(i) + "_")
	}
	for _, args := range []map[string]any{
		{"collection": coll, "sum": f},
		{"collection": coll, "average": f},
		{"collection": coll, "count": true, "sum": f[:5]},
		{"collection": coll, "count": true, "average": f[:5]},
		{"collection": coll, "count": true, "sum": f[:3], "average": f[:2]},
		{"collection": coll, "sum": f[:3], "average": f[:3]},
	} {
		before := api.count()
		countDocsExpectError(t, cs, args)
		if api.count() != before {
			t.Errorf("six aggregations %v sent a request to Data API", args)
		}
	}

	// Exactly five requested numbers must succeed.
	for _, args := range []map[string]any{
		{"collection": coll, "sum": f[:5]},
		{"collection": coll, "average": f[:5]},
		{"collection": coll, "count": true, "sum": f[:4]},
		{"collection": coll, "count": true, "sum": f[:2], "average": f[:2]},
	} {
		res, err := countDocsCall(t, cs, "data_aggregate", args)
		if err != nil || res.IsError {
			t.Errorf("five aggregations %v failed: err=%v text=%s", args, err, countDocsText(res))
		}
	}
}

func TestCountDocsOddNames(t *testing.T) {
	subcoll := "users/" + countDocsWord("u_") + "/orders"
	// Colliding field names ("count", "sum", "average", "aggregate_0") plus
	// nested, spaced, quoted, and Unicode field names.
	oddSets := []struct {
		coll  string
		count bool
		sum   []string
		avg   []string
	}{
		{
			coll:  subcoll,
			count: true,
			sum:   []string{"count", "aggregate_0"},
			avg:   []string{"count", "average"},
		},
		{
			coll:  "shops/s-1/items",
			count: false,
			sum:   []string{"price.cents", "total €", `a"b`},
			avg:   []string{"量", "sum"},
		},
	}

	for _, tc := range oddSets {
		sums := map[string]float64{}
		avgs := map[string]any{}
		for i, f := range tc.sum {
			sums[f] = float64(10*(i+1) + rand.IntN(9))
		}
		for i, f := range tc.avg {
			avgs[f] = float64(20*(i+1)+rand.IntN(9)) + 0.5
		}
		wantN := int64(2 + rand.IntN(20))

		api := &countDocsAPI{
			handler: func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				aggs, err := countDocsParseAggs(body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
					return
				}
				_ = aggs
				_ = json.NewEncoder(w).Encode(countDocsAnswer(body, wantN, sums, avgs))
			},
		}
		dsrv := httptest.NewServer(api)
		t.Cleanup(dsrv.Close)
		cs := countDocsConnect(t, dsrv.URL, nil)

		args := map[string]any{"collection": tc.coll, "sum": tc.sum, "average": tc.avg}
		if tc.count {
			args["count"] = true
		}
		res, err := countDocsCall(t, cs, "data_aggregate", args)
		if err != nil || res.IsError {
			t.Fatalf("odd names %+v failed: err=%v res=%s", tc, err, countDocsText(res))
		}
		req := api.last()
		if req.Body["collection"] != tc.coll {
			t.Errorf("collection sent = %v, want %q", req.Body["collection"], tc.coll)
		}
		got := countDocsDecode(t, res)
		if tc.count && got["count"] != float64(wantN) {
			t.Errorf("count = %v, want %d", got["count"], wantN)
		}
		gotSums, _ := got["sum"].(map[string]any)
		for f, wv := range sums {
			if gotSums[f] != wv {
				t.Errorf("sum[%q] = %v, want %v", f, gotSums[f], wv)
			}
		}
		gotAvgs, _ := got["average"].(map[string]any)
		for f, wv := range avgs {
			if gotAvgs[f] != wv {
				t.Errorf("average[%q] = %v, want %v", f, gotAvgs[f], wv)
			}
		}
	}
}

func TestCountDocsAuthAndHeaders(t *testing.T) {
	tokenA := "Bearer " + countDocsWord("tokA_")
	tokenB := "Bearer " + countDocsWord("tokB_")
	payloadA := countDocsWord("pay_")
	causeA := countDocsWord("cause_")
	denyMsg := "denied by rule " + countDocsWord("r_")
	countA := int64(5 + rand.IntN(20))
	countB := countA + 10 + int64(rand.IntN(20))

	api := &countDocsAPI{
		handler: func(w http.ResponseWriter, r *http.Request, body map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Header.Get("Authorization") {
			case tokenA:
				_ = json.NewEncoder(w).Encode(countDocsAnswer(body, countA, nil, nil))
			case tokenB:
				_ = json.NewEncoder(w).Encode(countDocsAnswer(body, countB, nil, nil))
			default:
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": denyMsg})
			}
		},
	}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)

	// One shared MCP server served to three callers with different credentials.
	msrv := httptest.NewServer((&Server{DataURL: dsrv.URL, Version: "test"}).Handler())
	t.Cleanup(msrv.Close)
	dial := func(h http.Header) *mcp.ClientSession {
		c := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   msrv.URL,
			HTTPClient: &http.Client{Transport: headerTransport{h}, Timeout: 10 * time.Second},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}

	csA := dial(http.Header{"Authorization": {tokenA}, caller.PayloadHeader: {payloadA}, dataapi.HeaderCausation: {causeA}})
	csB := dial(http.Header{"Authorization": {tokenB}})
	csDenied := dial(http.Header{"Authorization": {"Bearer wrong"}})

	resA, err := countDocsCall(t, csA, "data_aggregate", map[string]any{"collection": "orders", "count": true})
	if err != nil || resA.IsError {
		t.Fatalf("caller A failed: err=%v res=%s", err, countDocsText(resA))
	}
	reqA := api.last()
	if reqA.Headers.Get("Authorization") != tokenA || reqA.Headers.Get(caller.PayloadHeader) != payloadA || reqA.Headers.Get(dataapi.HeaderCausation) != causeA {
		t.Errorf("forwarded headers = auth:%q payload:%q cause:%q", reqA.Headers.Get("Authorization"), reqA.Headers.Get(caller.PayloadHeader), reqA.Headers.Get(dataapi.HeaderCausation))
	}
	if got := countDocsDecode(t, resA)["count"]; got != float64(countA) {
		t.Errorf("caller A count = %v, want %d", got, countA)
	}

	resB, err := countDocsCall(t, csB, "data_aggregate", map[string]any{"collection": "orders", "count": true})
	if err != nil || resB.IsError {
		t.Fatalf("caller B failed: err=%v res=%s", err, countDocsText(resB))
	}
	if got := countDocsDecode(t, resB)["count"]; got != float64(countB) {
		t.Errorf("caller B count = %v, want %d", got, countB)
	}

	resDenied, err := countDocsCall(t, csDenied, "data_aggregate", map[string]any{"collection": "orders", "count": true})
	if err != nil {
		t.Fatalf("denied call returned protocol error instead of tool error: %v", err)
	}
	if !resDenied.IsError || !strings.Contains(countDocsText(resDenied), denyMsg) {
		t.Errorf("denied call: isError=%v text=%q, want isError with %q", resDenied.IsError, countDocsText(resDenied), denyMsg)
	}
}

func TestCountDocsInvalidInputs(t *testing.T) {
	coll := countDocsWord("inv_")
	field := countDocsWord("amt_")
	api := &countDocsAPI{}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)
	cs := countDocsConnect(t, dsrv.URL, nil)

	badArgs := []struct {
		name string
		args map[string]any
	}{
		{"missing collection", map[string]any{"count": true}},
		{"empty collection", map[string]any{"collection": "", "count": true}},
		{"empty sum field", map[string]any{"collection": coll, "sum": []any{""}}},
		{"empty second sum field", map[string]any{"collection": coll, "sum": []any{field, ""}}},
		{"empty average field", map[string]any{"collection": coll, "average": []any{""}}},
		{"duplicate sum field", map[string]any{"collection": coll, "sum": []any{field, field}}},
		{"duplicate average field", map[string]any{"collection": coll, "average": []any{field, field}}},
		{"separated duplicate in sum", map[string]any{"collection": coll, "sum": []any{field, field + "other", field}}},
		{"separated duplicate in average", map[string]any{"collection": coll, "average": []any{field, field + "other", field}}},
		{"unknown key avg", map[string]any{"collection": coll, "avg": []any{field}}},
		{"unknown key extra", map[string]any{"collection": coll, "count": true, "extra": true}},
		{"unknown key limit", map[string]any{"collection": coll, "count": true, "limit": 10}},
	}
	for _, tc := range badArgs {
		before := api.count()
		countDocsExpectError(t, cs, tc.args)
		if api.count() != before {
			t.Errorf("%s (%v): reached Data API (%d requests), want 0", tc.name, tc.args, api.count()-before)
		}
	}

	// The same field in both sum and average is valid, not a duplicate.
	res, err := countDocsCall(t, cs, "data_aggregate", map[string]any{
		"collection": coll,
		"sum":        []any{field},
		"average":    []any{field},
	})
	if err != nil || res.IsError {
		t.Errorf("valid same field in sum and average failed: err=%v res=%s", err, countDocsText(res))
	}
}

func TestCountDocsBackendErrors(t *testing.T) {
	coll := countDocsWord("err_")
	field := countDocsWord("val_")
	errWord := countDocsWord("boom_")

	badResponses := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, body map[string]any)
		wantMsg string
	}{
		{
			name: "400 bad request",
			handler: func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "bad filter " + errWord})
			},
			wantMsg: errWord,
		},
		{
			name: "500 internal error",
			handler: func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "storage down " + errWord})
			},
			wantMsg: errWord,
		},
		{
			name: "malformed json",
			handler: func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"result":`))
			},
		},
		{
			name: "missing result object",
			handler: func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"readAt":1}`))
			},
		},
		{
			name: "missing requested alias in result",
			handler: func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"result":{},"readAt":1}`))
			},
		},
	}

	// Start with all three requested aliases present. Change just one result,
	// preserving the other two and whatever alias convention the client uses.
	for _, broken := range []struct {
		op    string
		omit  bool
		value any
	}{
		{"count", true, nil}, {"sum", true, nil}, {"avg", true, nil},
		{"count", false, nil}, {"sum", false, nil}, {"count", false, "3"},
		{"sum", false, "14.25"}, {"avg", false, false},
	} {
		name := fmt.Sprintf("invalid %s: omitted=%t value=%v", broken.op, broken.omit, broken.value)
		api := &countDocsAPI{handler: func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
			aggs, err := countDocsParseAggs(body)
			if err != nil || len(aggs) != 3 {
				t.Errorf("%s: unexpected aggregations %v: %v", name, aggs, err)
				return
			}
			reply := countDocsAnswer(body, 3, map[string]float64{field: 14.25}, map[string]any{field: 4.75})
			result := reply["result"].(map[string]any)
			for _, a := range aggs {
				if a.Op != broken.op {
					continue
				}
				if broken.omit {
					delete(result, a.Alias)
				} else {
					result[a.Alias] = broken.value
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		}}
		dsrv := httptest.NewServer(api)
		t.Cleanup(dsrv.Close)
		cs := countDocsConnect(t, dsrv.URL, nil)
		args := map[string]any{"collection": coll, "count": true, "sum": []string{field}, "average": []string{field}}
		res, err := countDocsCall(t, cs, "data_aggregate", args)
		if err != nil || !res.IsError || api.count() == 0 {
			t.Errorf("%s: want tool error after API call, got %v, %v", name, res, err)
		}
	}
	for _, tc := range badResponses {
		api := &countDocsAPI{handler: tc.handler}
		dsrv := httptest.NewServer(api)
		t.Cleanup(dsrv.Close)
		cs := countDocsConnect(t, dsrv.URL, nil)

		calls := []map[string]any{{
			"collection": coll,
			"count":      true,
			"sum":        []any{field},
			"average":    []any{field},
		}}
		if tc.name == "missing requested alias in result" {
			calls = []map[string]any{
				{"collection": coll, "count": true},
				{"collection": coll, "sum": []any{field}},
				{"collection": coll, "average": []any{field}},
			}
		}
		for _, args := range calls {
			res, err := countDocsCall(t, cs, "data_aggregate", args)
			if err != nil {
				t.Fatalf("%s (%v): protocol error %v, want tool error", tc.name, args, err)
			}
			if !res.IsError {
				t.Errorf("%s (%v): succeeded with %q instead of returning tool error", tc.name, args, countDocsText(res))
			}
			if tc.wantMsg != "" && !strings.Contains(countDocsText(res), tc.wantMsg) {
				t.Errorf("%s (%v): tool error %q does not include API message %q", tc.name, args, countDocsText(res), tc.wantMsg)
			}
		}
	}

	// Unreachable Data API must also fail rather than returning zeros.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := "http://" + ln.Addr().String()
	_ = ln.Close()
	cs := countDocsConnect(t, closedAddr, nil)
	res, err := countDocsCall(t, cs, "data_aggregate", map[string]any{"collection": coll, "count": true})
	if err == nil && !res.IsError {
		t.Errorf("unreachable Data API succeeded with %q", countDocsText(res))
	}
}

func TestCountDocsOtherToolsUnchanged(t *testing.T) {
	f := &fakeData{}
	cs := connect(t, f, http.Header{"Authorization": {"Bearer good"}, "Ce-Causationid": {"ev-9"}})

	for _, tc := range []struct {
		tool   string
		args   map[string]any
		method string
		path   string
	}{
		{"data_get", map[string]any{"path": "orders/o1"}, http.MethodGet, "/v1/documents/orders/o1?consistency=strong"},
		{"data_query", map[string]any{"collection": "orders", "limit": 2}, http.MethodPost, "/v1/query"},
		{"data_search", map[string]any{"collection": "orders", "text": "lamp"}, http.MethodPost, "/v1/search"},
		{"data_create", map[string]any{"collection": "orders", "id": "o2", "data": map[string]any{"total": 5}}, http.MethodPost, "/v1/documents/orders/o2"},
		{"data_update", map[string]any{"path": "orders/o2", "fields": map[string]any{"total": 6}}, http.MethodPatch, "/v1/documents/orders/o2?updateMask=total"},
	} {
		res := call(t, cs, tc.tool, tc.args)
		if res.IsError {
			t.Fatalf("%s failed: %s", tc.tool, text(res))
		}
		got := f.last()
		if got.Method != tc.method || got.Path != tc.path {
			t.Errorf("%s: got %s %s, want %s %s", tc.tool, got.Method, got.Path, tc.method, tc.path)
		}
	}
}

func TestCountDocsDemo(t *testing.T) {
	api := &countDocsAPI{
		handler: func(w http.ResponseWriter, r *http.Request, body map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") != "Bearer alice" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"denied by rule orders-read"}`))
				return
			}
			if body["collection"] == "empty" {
				_ = json.NewEncoder(w).Encode(countDocsAnswer(body, 0, map[string]float64{"total": 0}, map[string]any{"total": nil}))
				return
			}
			_ = json.NewEncoder(w).Encode(countDocsAnswer(body, 12, map[string]float64{"total": 480}, map[string]any{"total": 40}))
		},
	}
	dsrv := httptest.NewServer(api)
	t.Cleanup(dsrv.Close)

	csAlice := countDocsConnect(t, dsrv.URL, http.Header{"Authorization": {"Bearer alice"}})
	csGuest := countDocsConnect(t, dsrv.URL, nil)

	show := func(label string, cs *mcp.ClientSession, args map[string]any) (*mcp.CallToolResult, error) {
		inJSON, _ := json.Marshal(args)
		fmt.Printf("%s: data_aggregate %s\n", label, inJSON)
		res, err := countDocsCall(t, cs, "data_aggregate", args)
		if err != nil {
			fmt.Printf("  error: %v\n", err)
			return nil, err
		}
		if res.IsError {
			fmt.Printf("  tool error: %s\n", text(res))
			return res, nil
		}
		fmt.Printf("  result: %s\n", text(res))
		return res, nil
	}

	res1, err1 := show("open orders", csAlice, map[string]any{
		"collection": "orders",
		"where":      []any{map[string]any{"field": "status", "op": "==", "value": "open"}},
		"count":      true,
		"sum":        []any{"total"},
		"average":    []any{"total"},
	})
	res2, err2 := show("empty collection", csAlice, map[string]any{
		"collection": "empty",
		"count":      true,
		"average":    []any{"total"},
	})
	res3, err3 := show("unauthorized caller", csGuest, map[string]any{
		"collection": "orders",
		"count":      true,
	})

	if err1 != nil || res1.IsError {
		t.Fatalf("open orders failed: err=%v res=%v", err1, res1)
	}
	got1 := countDocsDecode(t, res1)
	if got1["count"] != float64(12) ||
		!reflect.DeepEqual(got1["sum"], map[string]any{"total": float64(480)}) ||
		!reflect.DeepEqual(got1["average"], map[string]any{"total": float64(40)}) {
		t.Errorf("open orders = %#v, want count=12 sum={total:480} average={total:40}", got1)
	}
	if err2 != nil || res2.IsError {
		t.Fatalf("empty collection failed: err=%v res=%v", err2, res2)
	}
	got2 := countDocsDecode(t, res2)
	if got2["count"] != float64(0) {
		t.Errorf("empty count = %v, want 0", got2["count"])
	}
	if _, hasSum := got2["sum"]; hasSum {
		t.Errorf("empty collection returned unrequested sum: %#v", got2["sum"])
	}
	if avg, ok := got2["average"].(map[string]any); !ok || avg["total"] != nil {
		t.Errorf("empty average = %#v, want {\"total\": nil}", got2["average"])
	}
	if err3 != nil || !res3.IsError || !strings.Contains(text(res3), "orders-read") {
		t.Errorf("unauthorized caller: err=%v res=%v, want tool error with orders-read", err3, res3)
	}
}
