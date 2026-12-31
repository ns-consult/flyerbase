package dataapi

import (
	"fmt"
	"strings"
	"testing"
)

// The nearest documents that the caller may list, whatever others are nearer.
func TestNearestThroughAPI(t *testing.T) {
	f := setup(t)
	var last float64
	for i, who := range []string{"bob", "bob", "alice", "bob", "alice", "alice"} {
		body := post(who, "private", false)
		body["v"] = map[string]any{"__type__": "__vector__", "value": []any{i, 0}}
		st, out := f.do(t, call{who: who, method: "POST", path: fmt.Sprintf("posts/n%d", i), body: body})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	nearest := map[string]any{"field": "v", "vector": []any{0, 0}, "measure": "euclidean"}
	st, out := f.query(t, "alice", map[string]any{"collection": "posts", "limit": 2, "minVersion": last, "nearest": nearest})
	if st != 200 || docPaths(out) != "posts/n2,posts/n4" || out["nextCursor"] != nil {
		t.Fatalf("%d %v", st, out)
	}
	if d := out["documents"].([]any)[1].(map[string]any)["distance"]; d != 4.0 {
		t.Errorf("distance %v, want 4", d)
	}
	nearest["measure"] = "cosine"
	st, out = f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10, "nearest": nearest})
	if docs, _ := out["documents"].([]any); st != 200 || len(docs) != 3 || docs[0].(map[string]any)["distance"] != "NaN" {
		t.Errorf("a vector of zeros has no angle: %d %v", st, out)
	}

	for want, body := range map[string]map[string]any{
		"takes no cursor": {"startAfter": "eyJwIjoicG9zdHMvbjEifQ"},
		"measure":         {"nearest": map[string]any{"field": "v", "vector": []any{1}, "measure": "manhattan"}},
		"of 1 to 2048":    {"nearest": map[string]any{"field": "v", "vector": []any{}, "measure": "cosine"}},
		"holds no vector": {"nearest": map[string]any{"field": "__name__", "vector": []any{1}, "measure": "cosine"}},
	} {
		if body["nearest"] == nil {
			body["nearest"] = nearest
		}
		body["collection"] = "posts"
		if st, out := f.query(t, "alice", body); st != 400 || !strings.Contains(fmt.Sprint(out["error"]), want) {
			t.Errorf("%s: %d %v", want, st, out)
		}
	}
}
