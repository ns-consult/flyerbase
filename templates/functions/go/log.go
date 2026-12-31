package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

// newLogger writes JSON lines with the fields that log services read (severity,
// message), the function and its revision. Lines logged with handle's ctx, as with
// slog.InfoContext, have the trace of the write that the event is about, too.
func newLogger(w io.Writer) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if len(groups) > 0 {
			return a
		}
		switch a.Key {
		case slog.MessageKey:
			a.Key = "message"
		case slog.LevelKey:
			a.Key = "severity"
			if a.Value.String() == slog.LevelWarn.String() {
				a.Value = slog.StringValue("WARNING")
			}
		}
		return a
	}})
	return slog.New(traceHandler{h}).With(
		"project", os.Getenv("FLYERBASE_PROJECT"), "env", os.Getenv("FLYERBASE_ENV"),
		"function", os.Getenv("FLYERBASE_FUNCTION"), "revision", os.Getenv("K_REVISION"))
}

type traceKey struct{}

// withTrace keeps the trace id of e's traceparent for the lines logged with the context.
func withTrace(ctx context.Context, e cloudevents.Event) context.Context {
	tp, _ := e.Extensions()["traceparent"].(string)
	if parts := strings.Split(tp, "-"); len(parts) >= 4 {
		return context.WithValue(ctx, traceKey{}, parts[1])
	}
	return ctx
}

type traceHandler struct{ slog.Handler }

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if id, ok := ctx.Value(traceKey{}).(string); ok {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return traceHandler{h.Handler.WithAttrs(as)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{h.Handler.WithGroup(name)}
}
