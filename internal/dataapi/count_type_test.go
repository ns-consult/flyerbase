package dataapi

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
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
