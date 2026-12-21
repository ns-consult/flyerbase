// Package openapitest checks the traffic of handler tests against an
// OpenAPI document.
package openapitest

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/openapi"
)

var dataAPI = sync.OnceValues(func() (*openapi.Spec, error) { return openapi.Load(schemas.DataAPI) })

// DataAPI wraps a Data API handler so that every exchange is checked
// against docs/schemas/openapi/data-api.openapi.json.
func DataAPI(t testing.TB, h http.Handler) http.Handler {
	t.Helper()
	s, err := dataAPI()
	if err != nil {
		t.Fatal(err)
	}
	return Handler(t, s, h)
}

// Handler wraps h so that every exchange it serves is checked against
// spec; a mismatch fails t.
func Handler(t testing.TB, spec *openapi.Spec, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req []byte
		if r.Body != nil {
			var err error
			if req, err = io.ReadAll(r.Body); err != nil {
				t.Errorf("openapitest: reading the request body: %v", err)
			}
			r.Body = io.NopCloser(bytes.NewReader(req))
		}
		rec := &recorder{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		err := spec.Check(openapi.Exchange{
			Method: r.Method, Path: r.URL.Path, RequestType: r.Header.Get("Content-Type"), Request: req,
			Status: rec.status, Header: w.Header(), Response: rec.body.Bytes(),
		})
		if err != nil {
			t.Errorf("openapitest: %v", err)
		}
	})
}

type recorder struct {
	http.ResponseWriter
	mu     sync.Mutex
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	r.mu.Lock()
	if r.status == 0 {
		r.status = code
	}
	r.mu.Unlock()
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.body.Write(b)
	r.mu.Unlock()
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
