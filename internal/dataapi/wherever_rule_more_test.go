package dataapi

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// planned sends a query or an aggregation and returns how it was planned, or
// "" if it was refused before that.
func (d *whereverRuleDocs) planned(who *Claims, path string, body map[string]any) (rules.PlanOutcome, int) {
	d.t.Helper()
	*d.plans.last = rules.Plan{}
	status, _ := d.send(who, http.MethodPost, path, body)
	return d.plans.last.Outcome, status
}

// whereverPlaces are paths of one collection, at the top and ever deeper.
func whereverPlaces(coll string) []string {
	places := []string{coll}
	above := ""
	for i := range 9 {
		above += fmt.Sprintf("%c%d/%x/", 'a'+rand.IntN(26), i, rand.IntN(4096))
		if i != 5 && i != 6 {
			places = append(places, above+coll)
		}
	}
	return places
}

func TestWhereverRuleDataAPIAnyDepth(t *testing.T) {
	coll := fmt.Sprintf("logs%d", rand.IntN(1_000_000))
	for name, rule := range map[string]string{
		"one match": "match /{path=**}/%s/{id} {%s}",
		"nested":    "match /{path=**} {\n match /%s/{id} {%s}\n}",
	} {
		t.Run(name, func(t *testing.T) {
			d := newWhereverRuleDocs(t, fmt.Sprintf(rule, coll, `
  allow read: if resource.data.open == true;
  allow create: if request.resource.data.owner == request.auth.uid;
  allow update: if resource.data.owner == request.auth.uid;
  allow delete: if request.auth.uid == 'admin';
`))
			ana, bo, admin := &Claims{Sub: "ana"}, &Claims{Sub: "bo"}, &Claims{Sub: "admin"}
			for _, in := range whereverPlaces(coll) {
				doc := whereverDocURL(in + "/d1")
				for _, step := range []struct {
					who          *Claims
					method, path string
					body         any
					want         int
				}{
					{bo, http.MethodPost, doc, map[string]any{"owner": "ana"}, http.StatusForbidden},
					{ana, http.MethodPost, doc, map[string]any{"owner": "ana"}, http.StatusCreated},
					{bo, http.MethodPatch, doc + "?updateMask=v", map[string]any{"v": 1}, http.StatusForbidden},
					{ana, http.MethodPatch, doc + "?updateMask=v", map[string]any{"v": 1}, http.StatusOK},
					{ana, http.MethodPost, whereverDocURL(in + "/d1/notes/n1"), map[string]any{"owner": "ana"}, http.StatusForbidden},
					{ana, http.MethodPost, whereverDocURL(in + "x/d1"), map[string]any{"owner": "ana"}, http.StatusForbidden},
					{ana, http.MethodDelete, doc, nil, http.StatusForbidden},
					{admin, http.MethodDelete, doc, nil, http.StatusOK},
				} {
					if status, body := d.send(step.who, step.method, step.path, step.body); status != step.want {
						t.Errorf("%s %s by %s: %d %s, want %d", step.method, step.path, step.who.Sub, status, body, step.want)
					}
				}
				if !d.askGet("", in+"/d1", map[string]any{"open": true}) || d.askGet("", in+"/d1", map[string]any{"open": false}) {
					t.Errorf("get %s/d1: only an open document may be read", in)
				}
				count := []map[string]any{{"alias": "n", "op": "count"}}
				if got, status := d.planned(bo, "/v1/query", map[string]any{"collection": in, "limit": 5}); got != rules.PlanConditional {
					t.Errorf("query %s: %q (HTTP %d), want only the open ones", in, got, status)
				}
				if got, status := d.planned(bo, "/v1/aggregate", map[string]any{"collection": in, "aggregations": count}); got != rules.PlanConditional {
					t.Errorf("count %s: %q (HTTP %d), want only the open ones", in, got, status)
				}
				if got, status := d.planned(bo, "/v1/query", map[string]any{"collection": in + "/d1/notes", "limit": 5}); got != "" || status != http.StatusForbidden {
					t.Errorf("query %s/d1/notes: %q (HTTP %d), want 403", in, got, status)
				}
			}
			if got, status := d.planned(bo, "/v1/query", map[string]any{"collectionGroup": coll, "limit": 5}); got != "" || status != http.StatusForbidden {
				t.Errorf("a query over all %s: %q (HTTP %d), want 403 as today", coll, got, status)
			}
		})
	}
}

// Other matches of the same document count over the Data API too, a batch
// goes through whole or not at all, and get() works at every depth.
func TestWhereverRuleDataAPIBesideOthers(t *testing.T) {
	d := newWhereverRuleDocs(t,
		"match /{path=**}/items/{item} {",
		"  allow create: if request.resource.data.owner == request.auth.uid;",
		"  allow get: if get(/databases/$(database)/documents/staff/$(request.auth.uid)).data.role == 'reader';",
		"  allow list: if request.auth.uid == 'lister';",
		"}",
		"match /homes/{below=**} { allow read, write: if request.auth.uid == 'keeper'; }",
		"match /tools/{tool} { allow read, write; }",
		"match /{any=**}/orders/{order} { allow get; }",
	)
	ana, keeper, lister := &Claims{Sub: "ana"}, &Claims{Sub: "keeper"}, &Claims{Sub: "lister"}
	body := map[string]any{"owner": "ana"}
	for _, tc := range []struct {
		who  *Claims
		path string
		want int
	}{
		{keeper, "homes/h1/items/a", http.StatusCreated},
		{keeper, "homes/h1/rooms/r1/items/a", http.StatusCreated},
		{keeper, "sheds/h1/items/a", http.StatusForbidden},
		{keeper, "sheds/h1/homes/h1/items/a", http.StatusForbidden},
		{ana, "homes/h1/rooms/r1/items/b", http.StatusCreated},
		{ana, "tools/t1", http.StatusCreated},
		{ana, "sheds/h1/tools/t1", http.StatusForbidden},
		{ana, "tools/t1/tools/t2", http.StatusForbidden},
	} {
		if status, said := d.send(tc.who, http.MethodPost, whereverDocURL(tc.path), body); status != tc.want {
			t.Errorf("create %s by %s: %d %s, want %d", tc.path, tc.who.Sub, status, said, tc.want)
		}
	}
	for _, tc := range []struct {
		who  *Claims
		coll string
		want rules.PlanOutcome
	}{
		{keeper, "homes/h1/rooms/r1/items", rules.PlanAllowAll},
		{lister, "homes/h1/rooms/r1/items", rules.PlanAllowAll},
		{ana, "homes/h1/rooms/r1/items", rules.PlanDenyAll},
		{keeper, "sheds/h1/rooms/r1/items", rules.PlanDenyAll},
		{ana, "tools", rules.PlanAllowAll},
		{ana, "sheds/h1/tools", ""},
	} {
		got, status := d.planned(tc.who, "/v1/query", map[string]any{"collection": tc.coll, "limit": 5})
		if got != tc.want && (tc.want == rules.PlanAllowAll || got == rules.PlanAllowAll || got == rules.PlanConditional) {
			t.Errorf("query %s by %s: %q (HTTP %d), want %q", tc.coll, tc.who.Sub, got, status, tc.want)
		}
	}

	batch := func(paths ...string) (int, string) {
		var writes []any
		for _, p := range paths {
			writes = append(writes, map[string]any{"op": "set", "path": p, "data": body})
		}
		return d.send(ana, http.MethodPost, "/v1/batch", map[string]any{"writes": writes})
	}
	if status, said := batch("items/n1", "a/1/items/n1", "a/1/b/2/c/3/items/n1"); status != http.StatusOK {
		t.Errorf("a batch at three depths: %d %s, want 200", status, said)
	}
	if status, said := batch("a/1/items/n2", "a/1/items/n1/notes/n2"); status != http.StatusForbidden {
		t.Errorf("a batch with a write that no rule covers: %d %s, want 403", status, said)
	}
	// Had the batch left its first document, this create would find it.
	if status, said := d.send(ana, http.MethodPost, whereverDocURL("a/1/items/n2"), body); status != http.StatusCreated {
		t.Errorf("after a refused batch: %d %s, want 201", status, said)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for _, path := range []string{"items/x", "a/1/items/x", "a/1/b/2/c/3/d/4/items/x"} {
		for role, want := range map[string]bool{"reader": true, "guest": false} {
			got := AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{UID: "ana", Get: path, Documents: map[string]map[string]any{
				path: {"v": 1}, "staff/ana": {"role": role}, "a/1/staff/ana": {"role": "reader"},
			}}, time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
			if got != want {
				t.Errorf("get %s as a %s: allowed is %v, want %v", path, role, got, want)
			}
		}
		if deep := strings.Replace(path, "items/", "orders/", 1); !d.askGet("", deep, map[string]any{}) {
			t.Errorf("get %s: refused", deep)
		}
	}
}
