package dataapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// A count has nobody to ask the rules again for each document, so it goes by the
// type that a rule asks for too.
func TestCountGoesByAFieldsType(t *testing.T) {
	rules := []string{
		"resource.data.t is string", "resource.data.t is bool", "resource.data.t is list", "resource.data.t is map",
		"resource.data.t is number", "resource.data.t is int", "resource.data.t is float",
		"resource.data.m.t is string", "resource.data.m.t is list", "resource.data.m.t is number",
		"resource.data.t is string || request.auth.uid == 'cyd'",
		"resource.data.t is string && resource.data.t != 'a'", "resource.data.t is bool && resource.data.t != true",
		"resource.data.t is list && !('a' in resource.data.t)",
	}
	values := []any{"a", "", "2026-12-29T00:00:00Z", true, false, int64(1), 1.5, []any{}, []any{"a"}, map[string]any{}, map[string]any{"a": "b"}, nil}
	var b strings.Builder
	b.WriteString("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n")
	for i, r := range rules {
		fmt.Fprintf(&b, "    match /c%d/{id} { allow list: if %s; }\n", i, r)
	}
	b.WriteString("  }\n}\n")
	f, _ := setupFirestoreRules(t, b.String())
	server := Principal{AuthType: event.AuthWorkload, ID: "srv"}
	docs := []map[string]any{{}, {"m": map[string]any{}}, {"m": "a"}}
	for _, v := range values {
		docs = append(docs, map[string]any{"t": v, "m": map[string]any{"t": v}})
	}
	var last uint64
	for i := range rules {
		for j, d := range docs {
			doc, err := f.api.Create(t.Context(), server, fmt.Sprintf("c%d/d%d", i, j), d, "")
			if err != nil {
				t.Fatal(err)
			}
			last = doc.Version
		}
	}
	for i, r := range rules {
		for _, uid := range []string{"ann", "cyd"} {
			var want int64
			for j, d := range docs {
				_, ok, err := f.api.Allowed(t.Context(), lookupUser(uid), "list", fmt.Sprintf("c%d/d%d", i, j), d, nil)
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					want++
				}
			}
			n, err := lookupCount(t, f.api, lookupUser(uid), fmt.Sprintf("c%d", i), last)
			if errors.Is(err, ErrDenied) {
				continue // more than the rules allow is what mustn't come out
			}
			if err != nil || n != want {
				t.Errorf("count if %s: %s: %d (%v), one by one %d", r, uid, n, err, want)
			}
		}
	}
}

// A document that has kinds: a text that looks like a time is still a text
// when a rule compares it with a time.
func TestTellATimeTextBesideKinds(t *testing.T) {
	h := newFractionsHarness(t, "    match /docs/{id} { allow get: if true; }")
	text := `{"a":"2020-01-01T00:00:00.000000Z","k":"2026-07-01T00:00:00.000000Z"}`
	h.seed("docs/with-kinds", text, map[string]string{"k": "timestamp"})
	h.seed("docs/no-kinds", text, nil)
	for _, cond := range []string{
		"resource.data.a == timestamp.date(2020, 1, 1)",
		"resource.data.a != timestamp.date(2020, 1, 1)",
	} {
		if !tellUse(t, h, "get", cond) {
			t.Errorf("%s: the import reports it:\n%s", cond, h.res.Report.Markdown())
			continue
		}
		wantKinds := http.StatusForbidden
		if strings.Contains(cond, "!=") {
			wantKinds = http.StatusOK
		}
		if status, _ := h.doRaw(fractionsClaimsHeader("alice", ""), http.MethodGet, "/v1/documents/docs/with-kinds", ""); status != wantKinds {
			t.Errorf("%s: a text beside kinds gives HTTP %d, want %d", cond, status, wantKinds)
		}
	}
	if !tellUse(t, h, "get", "resource.data.a < request.time") {
		t.Fatal("without kinds, a text in the usual form still counts as a time")
	}
	if status, _ := h.doRaw(fractionsClaimsHeader("alice", ""), http.MethodGet, "/v1/documents/docs/no-kinds", ""); status != http.StatusOK {
		t.Errorf("without kinds, a text in the usual form gives HTTP %d, want 200", status)
	}
}

// A count under `v is string` counts only texts, as a list of that rule does.
func TestTellATimeCountIsString(t *testing.T) {
	src := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /notes/{id} { allow write: if true; allow list: if resource.data.v is string; }
  }
}`
	f, _ := setupFirestoreRules(t, src)
	f.api.AllowUnindexed = true
	writes := []map[string]any{
		{"op": "set", "path": "notes/text", "data": map[string]any{"v": "hello"}},
		{"op": "set", "path": "notes/time", "data": map[string]any{"v": "2026-07-01T00:00:00.000000Z"}, "types": map[string]any{"v": "timestamp"}},
		{"op": "set", "path": "notes/bytes", "data": map[string]any{"v": "YWI="}, "types": map[string]any{"v": "bytes"}},
		{"op": "set", "path": "notes/ref", "data": map[string]any{"v": "x/y"}, "types": map[string]any{"v": "reference"}},
	}
	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": writes})
	if st != 200 {
		t.Fatalf("seed: %d %v", st, out)
	}
	user := Principal{AuthType: event.AuthUser, ID: "alice", UID: "alice"}
	q := query.Query{Collection: "notes"}
	res, err := f.api.Query(t.Context(), user, QueryRequest{Query: q, MinVersion: 4, Whole: &WholeQuery{}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Documents) != 1 || res.Documents[0].Path != "notes/text" {
		t.Fatalf("the list finds %v, want only notes/text", res.Documents)
	}
	count, err := f.api.Aggregate(t.Context(), user, AggregateRequest{
		Query: q, MinVersion: 4, Aggregations: []query.Aggregation{{Op: "count", Alias: "n"}},
	})
	if errors.Is(err, ErrDenied) {
		return
	}
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n, _ := count.Result["n"].(int64); n != 1 {
		t.Errorf("the count is %v, the list finds 1", count.Result["n"])
	}
}
