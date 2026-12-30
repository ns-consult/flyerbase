package telemetry

import (
	"context"
	"io"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap/zapcore"
)

// Logs makes the service's log lines JSON, with the fields that log services
// look for: `severity`, `message` and `time`, the `service`, and the `trace_id`
// and `span_id` of what a line is about if the log call was given its context.
// FLYERBASE_LOG_FORMAT=text keeps Go's own format, for a terminal.
//
// Call it first in main. What the standard log package writes, such as
// net/http's errors, becomes a line of its own too.
func Logs(service string) {
	if os.Getenv("FLYERBASE_LOG_FORMAT") == "text" {
		return
	}
	slog.SetDefault(slog.New(logHandler(os.Stderr)).With("service", service))
}

func logHandler(w io.Writer) slog.Handler {
	return traced{slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if a.Value.Kind() == slog.KindDuration { // else nanoseconds, with no unit
			a.Value = slog.StringValue(a.Value.Duration().String())
		}
		if len(groups) > 0 {
			return a
		}
		switch a.Key {
		case slog.MessageKey:
			a.Key = "message"
		case slog.LevelKey:
			if l, ok := a.Value.Any().(slog.Level); ok {
				return slog.String("severity", severity(l))
			}
		}
		return a
	}})}
}

// severity is the name that cloud log services have for a level.
func severity(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARNING"
	case l >= slog.LevelInfo:
		return "INFO"
	}
	return "DEBUG"
}

// traced adds the span in a line's context.
type traced struct{ slog.Handler }

func (h traced) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h traced) WithAttrs(as []slog.Attr) slog.Handler { return traced{h.Handler.WithAttrs(as)} }
func (h traced) WithGroup(name string) slog.Handler    { return traced{h.Handler.WithGroup(name)} }

// ControllerLogs is Logs for what a controller writes through controller-runtime.
func ControllerLogs(c *zapcore.EncoderConfig) {
	if os.Getenv("FLYERBASE_LOG_FORMAT") == "text" {
		return
	}
	c.MessageKey, c.LevelKey, c.TimeKey = "message", "severity", slog.TimeKey
	c.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	c.EncodeLevel = func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
		// Zap counts -1, 0, 1, 2 where slog has -4, 0, 4, 8.
		enc.AppendString(severity(slog.Level(int(l) * 4)))
	}
}
