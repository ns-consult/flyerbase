package conformance

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fn is a small function that follows the protocol unless a fault is set.
func fn(fault string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ce-specversion") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var data map[string]any
		if err := json.Unmarshal(body, &data); err != nil {
			if fault == "bad-data-500" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("ce-flyerbasedryrun") != "true" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		id := r.Header.Get("ce-id")
		if fault == "wrong-id" {
			id = "other"
		}
		w.Header().Set("ce-specversion", "1.0")
		w.Header().Set("ce-id", id)
		w.Header().Set("ce-source", r.Header.Get("ce-source"))
		w.Header().Set("ce-subject", r.Header.Get("ce-subject"))
		w.Header().Set("ce-type", DryRunType)
		w.Header().Set("Content-Type", "application/json")
		answer := `{"writes":[{"method":"PATCH","path":"summaries/c1","updateMask":"seen","body":{"seen":true}}]}`
		if fault == "get-write" {
			answer = `{"writes":[{"method":"GET","path":"summaries/c1"}]}`
		}
		_, _ = w.Write([]byte(answer))
	}
}

func run(t *testing.T, h http.Handler) map[string]Result {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	res, err := (&Kit{URL: srv.URL}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Result{}
	for _, r := range res {
		out[r.Name] = r
	}
	if len(out) != len(Checks) {
		t.Fatalf("results: %v", res)
	}
	return out
}

func TestConformingFunctionPasses(t *testing.T) {
	var got []http.Header
	res := run(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Clone())
		fn("")(w, r)
	}))
	for name, r := range res {
		if !r.OK {
			t.Errorf("%s: %s", name, r.Detail)
		}
	}
	// Deliveries look like the dispatcher's: binary mode with the envelope.
	h := got[0]
	for _, k := range []string{"ce-id", "ce-source", "ce-type", "ce-subject", "ce-authtype", "ce-authid", "ce-correlationid", "ce-hops", "ce-dataschema"} {
		if h.Get(k) == "" {
			t.Errorf("delivery has no %s: %v", k, h)
		}
	}
	if h.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type %q", h.Get("Content-Type"))
	}
}

func TestFaultsAreFound(t *testing.T) {
	for fault, c := range map[string]struct{ check, detail string }{
		"bad-data-500": {"bad-data", "status 500"},
		"wrong-id":     {"dry-run", `ce-id "other"`},
		"get-write":    {"dry-run", "function.v1.dryrun data"},
	} {
		res := run(t, fn(fault))
		r := res[c.check]
		if r.OK || !strings.Contains(r.Detail, c.detail) {
			t.Errorf("%s: %s = %+v, want a failure with %q", fault, c.check, r, c.detail)
		}
		for name, other := range res {
			if name != c.check && !other.OK {
				t.Errorf("%s: %s failed too: %s", fault, name, other.Detail)
			}
		}
	}
	res := run(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	for _, name := range []string{"accepts", "redelivery", "dry-run", "not-a-cloudevent", "bad-data"} {
		if res[name].OK {
			t.Errorf("a function that always fails passed %s", name)
		}
	}
}
