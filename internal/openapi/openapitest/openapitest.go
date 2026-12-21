// Package openapitest checks the traffic of handler tests against an
// OpenAPI document.
package openapitest

import (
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
	return openapi.Middleware(spec, h, func(err error) { t.Errorf("openapitest: %v", err) })
}
