package httproute

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rollout/knative"
)

const two = `{"spec": {"rules": [
  {"backendRefs": [{"name": "other"}, {"name": "old", "weight": 100}, {"name": "new", "weight": 0}]},
  {"backendRefs": [{"name": "old"}]},
  {"backendRefs": [{"name": "new"}, {"name": "old"}]}]}}`

func TestRoute(t *testing.T) {
	stored, status := two, 200
	var patched, got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path + " " + r.Header.Get("Authorization")
		if r.Method == http.MethodPatch {
			b, _ := io.ReadAll(r.Body)
			patched = r.Header.Get("Content-Type") + " " + string(b)
			w.WriteHeader(status)
			return
		}
		_, _ = io.WriteString(w, stored)
	}))
	defer srv.Close()
	rt := Router{API: &knative.REST{Host: srv.URL, Token: func() (string, error) { return "tok", nil }}}
	route := func(target string, weight int) error {
		patched = ""
		return rt.Route(t.Context(), rollout.Spec{Target: target}, rollout.Traffic{Stable: "old", Candidate: "new", Weight: weight})
	}

	if err := route("httproute/shop/checkout", 25); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal([]op{
		{"test", "/spec/rules/0/backendRefs/1/name", "old"}, {"add", "/spec/rules/0/backendRefs/1/weight", 75},
		{"test", "/spec/rules/0/backendRefs/2/name", "new"}, {"add", "/spec/rules/0/backendRefs/2/weight", 25},
		{"test", "/spec/rules/2/backendRefs/1/name", "old"}, {"add", "/spec/rules/2/backendRefs/1/weight", 75},
		{"test", "/spec/rules/2/backendRefs/0/name", "new"}, {"add", "/spec/rules/2/backendRefs/0/weight", 25},
	})
	if patched != "application/json-patch+json "+string(want) {
		t.Errorf("patch %s\nwant %s", patched, want)
	}
	if got != "/apis/gateway.networking.k8s.io/v1/namespaces/shop/httproutes/checkout Bearer tok" {
		t.Errorf("request %s", got)
	}
	stored = `{"spec": {"rules": [{"backendRefs": [{"name": "old", "weight": 100}, {"name": "new", "weight": 0}]}]}}`
	if err := route("httproute/shop/checkout", 0); err != nil || patched != "" {
		t.Errorf("nothing to change: %v, patch %s", err, patched)
	}
	status = http.StatusUnprocessableEntity
	if err := route("httproute/shop/checkout", 5); err == nil || !strings.Contains(err.Error(), "422") {
		t.Errorf("a refused patch: %v", err)
	}
	status = 200
	for stored2, want := range map[string]string{
		`{"spec": {"rules": [{"backendRefs": [{"name": "old"}]}, {"backendRefs": [{"name": "new"}]}]}}`: "no rule has both",
		`{"spec": {"rules": [{"backendRefs": [{"name": "old"}, {"name": "old"}, {"name": "new"}]}]}}`:   "two backends old",
	} {
		stored = stored2
		if err := route("httproute/shop/checkout", 5); err == nil || !strings.Contains(err.Error(), want) || patched != "" {
			t.Errorf("%s: %v, patch %s", want, err, patched)
		}
	}
	for _, target := range []string{"shop/checkout", "httproute/checkout", "httproute//checkout", "httproute/shop/", "httproute/a/b/c"} {
		if err := route(target, 5); err == nil {
			t.Errorf("target %s was taken", target)
		}
	}
}
