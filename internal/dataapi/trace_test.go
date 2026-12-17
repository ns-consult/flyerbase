package dataapi

import (
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestOneTraceFromWriteToReadable checks that a write's trace continues
// through the log into the materializer.
func TestOneTraceFromWriteToReadable(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	f := setup(t)
	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/traced", body: post("alice", "public", true)})
	if st != 201 {
		t.Fatal(st, out)
	}
	v := uint64(out["version"].(float64))
	if st, _ := f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/traced?minVersion=%d", v)}); st != 200 {
		t.Fatal(st)
	}

	// The materializer span is ended asynchronously after the commit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		byName := map[string]sdktrace.ReadOnlySpan{}
		for _, s := range rec.Ended() {
			if _, seen := byName[s.Name()]; !seen {
				byName[s.Name()] = s
			}
		}
		w, m, r := byName["dataapi.write"], byName["projection.materialize"], byName["rules.evaluate"]
		if w != nil && m != nil && r != nil {
			tid := w.SpanContext().TraceID()
			if m.SpanContext().TraceID() != tid || r.SpanContext().TraceID() != tid {
				t.Fatal("write, rules and materializer spans are in different traces")
			}
			if m.Parent().SpanID() != w.SpanContext().SpanID() {
				t.Fatal("materializer span is not a child of the write span")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("spans seen: %v", keys(byName))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
