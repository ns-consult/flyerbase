package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap/zapcore"
)

func TestLogLine(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(logHandler(&b)).With("service", "flyerbase-data")
	ctx, span := sdktrace.NewTracerProvider().Tracer("t").Start(t.Context(), "write")
	line := func() map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(b.Bytes(), &m); err != nil {
			t.Fatalf("%s: %v", b.Bytes(), err)
		}
		b.Reset()
		return m
	}

	log.WarnContext(ctx, "the write failed", "path", "posts/1", "err", errors.New("conflict"), "took", 1500*time.Millisecond)
	got := line()
	want := map[string]any{
		"severity": "WARNING", "message": "the write failed", "service": "flyerbase-data", "path": "posts/1", "err": "conflict", "took": "1.5s",
		"trace_id": span.SpanContext().TraceID().String(), "span_id": span.SpanContext().SpanID().String(), "time": got["time"],
	}
	if len(got) != len(want) {
		t.Errorf("fields %v, not %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s is %v, not %v", k, got[k], v)
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, got["time"].(string)); err != nil {
		t.Error(err)
	}

	log.Info("started")
	if got := line(); got["severity"] != "INFO" || got["trace_id"] != nil {
		t.Errorf("a line without a span: %v", got)
	}
	log.WithGroup("g").Error("x", "level", "mine")
	if got := line(); got["severity"] != "ERROR" || got["g"].(map[string]any)["level"] != "mine" {
		t.Errorf("a field of the caller's own: %v", got)
	}
}

func TestControllerSeverities(t *testing.T) {
	var c zapcore.EncoderConfig
	ControllerLogs(&c)
	for l, want := range map[zapcore.Level]string{zapcore.DebugLevel: "DEBUG", zapcore.InfoLevel: "INFO", zapcore.WarnLevel: "WARNING", zapcore.ErrorLevel: "ERROR"} {
		enc := zapcore.NewJSONEncoder(c)
		buf, err := enc.EncodeEntry(zapcore.Entry{Level: l, Message: "m"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(buf.Bytes(), &m); err != nil || m["severity"] != want || m["message"] != "m" {
			t.Errorf("%s: %v, %v", l, m, err)
		}
	}
}
