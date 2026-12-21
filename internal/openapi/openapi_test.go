package openapi_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/openapi"
)

func dataAPI(t *testing.T) *openapi.Spec {
	t.Helper()
	s, err := openapi.Load(schemas.DataAPI)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func jsonHeader(kv ...string) http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestOperation(t *testing.T) {
	s := dataAPI(t)
	for _, c := range []struct{ method, path, want string }{
		{"GET", "/v1/documents/posts/p1", "GET /v1/documents/{path}"},
		{"PATCH", "/v1/documents/projects/a/tasks/t1", "PATCH /v1/documents/{path}"},
		{"POST", "/v1/query", "POST /v1/query"},
		{"GET", "/v1/query", ""},
		{"GET", "/v1/documents/", ""},
		{"POST", "/v1/nope", ""},
		{"GET", "/healthz", "GET /healthz"},
	} {
		if got := s.Operation(c.method, c.path); got != c.want {
			t.Errorf("%s %s: got %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestCheck(t *testing.T) {
	s := dataAPI(t)
	write := `{"path":"posts/p1","version":3,"eventId":"e1","rulesetRevision":"r1"}`
	for _, c := range []struct {
		name string
		x    openapi.Exchange
		want string // "" = no mismatch, else a substring of the error
	}{
		{"read", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 200,
			Header: jsonHeader("ETag", `"3"`), Response: []byte(`{"path":"posts/p1","data":{"a":1},"version":3}`)}, ""},
		{"read without ETag", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 200,
			Header: jsonHeader(), Response: []byte(`{"path":"posts/p1","data":{},"version":3}`)}, "header ETag"},
		{"read with an extra field", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 200,
			Header: jsonHeader("ETag", `"3"`), Response: []byte(`{"path":"posts/p1","data":{},"version":3,"x":1}`)}, "response body"},
		{"create", openapi.Exchange{Method: "POST", Path: "/v1/documents/posts/p1", Request: []byte(`{"title":"t"}`), Status: 201,
			Header: jsonHeader("ETag", `"3"`), Response: []byte(write)}, ""},
		{"undeclared status", openapi.Exchange{Method: "POST", Path: "/v1/documents/posts/p1", Request: []byte(`{}`), Status: 202,
			Header: jsonHeader("ETag", `"3"`), Response: []byte(write)}, "status 202 is not declared"},
		{"error body", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 404,
			Header: jsonHeader(), Response: []byte(`{"error":"not found"}`)}, ""},
		{"error not JSON", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 404,
			Header: http.Header{"Content-Type": {"text/plain"}}, Response: []byte("not found")}, "Content-Type"},
		{"401 without WWW-Authenticate", openapi.Exchange{Method: "GET", Path: "/v1/documents/posts/p1", Status: 401,
			Header: jsonHeader(), Response: []byte(`{"error":"invalid token"}`)}, "WWW-Authenticate"},
		{"bad query refused", openapi.Exchange{Method: "POST", Path: "/v1/query", Request: []byte(`{"collection":"posts","bogus":1}`), Status: 400,
			Header: jsonHeader(), Response: []byte(`{"error":"bad"}`)}, ""},
		{"bad query served", openapi.Exchange{Method: "POST", Path: "/v1/query", Request: []byte(`{"collection":"posts","bogus":1}`), Status: 200,
			Header: jsonHeader(), Response: []byte(`{"documents":[],"readAt":1}`)}, "the request does not match"},
		{"null documents", openapi.Exchange{Method: "POST", Path: "/v1/query", Request: []byte(`{"collection":"posts"}`), Status: 200,
			Header: jsonHeader(), Response: []byte(`{"documents":null,"readAt":1}`)}, "response body"},
		{"commit", openapi.Exchange{Method: "POST", Path: "/v1/transactions/commit",
			Request: []byte(`{"reads":[{"path":"posts/p1","version":2}],"writes":[{"op":"update","path":"posts/p1","data":{"a":1}}]}`),
			Status:  200, Header: jsonHeader(), Response: []byte(`{"transactionId":"t","writes":[` + write + `]}`)}, ""},
		{"undeclared method", openapi.Exchange{Method: "OPTIONS", Path: "/v1/documents/posts/p1", Status: 405, Header: http.Header{}}, "not a declared operation"},
		{"undeclared route", openapi.Exchange{Method: "GET", Path: "/v2/x", Status: 404, Header: http.Header{}}, "not a declared operation"},
		{"healthz", openapi.Exchange{Method: "GET", Path: "/healthz", Status: 200, Header: http.Header{}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := s.Check(c.x)
			switch {
			case c.want == "" && err != nil:
				t.Fatal(err)
			case c.want != "" && err == nil:
				t.Fatalf("no mismatch, want one about %q", c.want)
			case c.want != "" && (!errors.Is(err, openapi.ErrMismatch) || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want a mismatch about %q", err, c.want)
			}
		})
	}
}

func TestLoadRefuses(t *testing.T) {
	for name, doc := range map[string]string{
		"not 3.1":      `{"openapi":"3.0.3","paths":{}}`,
		"dangling ref": `{"openapi":"3.1.0","paths":{"/a":{"get":{"responses":{"200":{"$ref":"#/components/responses/Nope"}}}}}}`,
		"no responses": `{"openapi":"3.1.0","paths":{"/a":{"get":{}}}}`,
		"bad schema":   `{"openapi":"3.1.0","paths":{"/a":{"get":{"responses":{"200":{"description":"x","content":{"application/json":{"schema":{"$ref":"#/components/schemas/Nope"}}}}}}}}}`,
	} {
		if _, err := openapi.Load([]byte(doc)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}
