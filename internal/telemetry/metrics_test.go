package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
)

func TestWithMetrics(t *testing.T) {
	shutdown, err := Setup(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	c, _ := otel.Meter("test").Int64Counter("flyerbase.test.hits")
	c.Add(context.Background(), 3)

	h := WithMetrics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("api " + r.URL.Path))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "flyerbase_test_hits_total{") || !strings.Contains(rec.Body.String(), "} 3") {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/v1/documents/a", "/"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", path, nil))
		if rec.Body.String() != "api "+path {
			t.Fatalf("%s: %q", path, rec.Body.String())
		}
	}
}
