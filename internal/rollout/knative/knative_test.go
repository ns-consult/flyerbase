package knative

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

func TestPlan(t *testing.T) {
	base := rollout.Traffic{Stable: "fn-00001", Candidate: "fn-00002"}
	cases := []struct {
		weight int
		mirror bool
		want   string
	}{
		{0, true, "fn-00001:100:current fn-00002:0:candidate"},
		{25, false, "fn-00001:75:current fn-00002:25:candidate"},
		{100, false, "fn-00002:100:current"},
		{0, false, "fn-00001:100:current"},
	}
	for _, c := range cases {
		tr := base
		tr.Weight, tr.Mirror = c.weight, c.mirror
		var got []string
		for _, tg := range Plan(tr) {
			if tg.LatestRevision == nil || *tg.LatestRevision {
				t.Fatal("revisions must be pinned")
			}
			got = append(got, strings.Join([]string{tg.RevisionName, itoa(*tg.Percent), tg.Tag}, ":"))
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("weight %d mirror %v: %s, want %s", c.weight, c.mirror, s, c.want)
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestRouterPatchesService(t *testing.T) {
	var gotPath, gotType, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("method %s", r.Method)
		}
		gotPath, gotType, gotAuth = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		if strings.Contains(r.URL.Path, "missing") {
			http.Error(w, `{"reason":"NotFound"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	rt := Router{Client: &REST{Host: srv.URL, Token: func() (string, error) { return "tok", nil }}}
	spec := rollout.Spec{ID: "ro", Kind: rollout.KindFunction, Target: "fns/publisher", Stable: "publisher-00001", Candidate: "publisher-00002"}
	if err := rt.Route(context.Background(), spec, rollout.Traffic{Stable: spec.Stable, Candidate: spec.Candidate, Weight: 10}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/apis/serving.knative.dev/v1/namespaces/fns/services/publisher" || gotType != "application/merge-patch+json" || gotAuth != "Bearer tok" {
		t.Fatalf("%s %s %s", gotPath, gotType, gotAuth)
	}
	tr := gotBody["spec"].(map[string]any)["traffic"].([]any)
	if len(tr) != 2 || tr[1].(map[string]any)["percent"].(float64) != 10 {
		t.Fatalf("%v", tr)
	}
	spec.Target = "fns/missing"
	if err := rt.Route(context.Background(), spec, rollout.Traffic{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want 404 error, got %v", err)
	}
	spec.Target = "publisher"
	if err := rt.Route(context.Background(), spec, rollout.Traffic{}); err == nil {
		t.Fatal("target without namespace must fail")
	}
}
