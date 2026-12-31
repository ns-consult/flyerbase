// Package telemetry sets up OpenTelemetry tracing and metrics for Flyerbase
// services, and carries trace context through events.
//
// A request's trace continues through the log: the Data API writes its span
// context into the event's traceparent, and every consumer (materializer,
// relationship applier, functions) starts its span as a child of it. One
// trace therefore spans gateway, Data API, rules engine, log, materializer
// and function. See docs/observability.md.
package telemetry

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	promexp "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/ns-consult/flyerbase/internal/privateca"
)

// Setup installs global trace and meter providers for a service. Traces go
// to the OTLP endpoint in OTEL_EXPORTER_OTLP_ENDPOINT when set (normally the
// OpenTelemetry Collector); metrics are served for Prometheus by
// MetricsHandler, and go to the same endpoint every minute too with
// OTEL_METRICS_EXPORTER=otlp. The returned function flushes and shuts down. As the first
// thing that every service does, it also has them trust a private certificate
// authority (package privateca).
func Setup(ctx context.Context, service string) (func(context.Context) error, error) {
	if err := privateca.Trust(); err != nil {
		return nil, err
	}
	res := resource.NewSchemaless(semconv.ServiceName(service))
	var tpOpts []sdktrace.TracerProviderOption
	tpOpts = append(tpOpts, sdktrace.WithResource(res))
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		tpOpts = append(tpOpts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	reg := prometheus.NewRegistry()
	exp, err := promexp.New(promexp.WithRegisterer(reg))
	if err != nil {
		return nil, err
	}
	mpOpts := []sdkmetric.Option{sdkmetric.WithReader(exp), sdkmetric.WithResource(res)}
	if os.Getenv("OTEL_METRICS_EXPORTER") == "otlp" {
		push, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return nil, err
		}
		mpOpts = append(mpOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(push)))
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)
	otel.SetMeterProvider(mp)
	registry = reg

	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, nil
}

var registry *prometheus.Registry

// MetricsHandler serves /metrics in Prometheus format.
func MetricsHandler() http.Handler {
	if registry == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

var prop = propagation.TraceContext{}

// TraceParent returns the W3C traceparent of the span in ctx, or "" if there
// is none. Writers put it in the event envelope.
func TraceParent(ctx context.Context) string {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ""
	}
	c := propagation.MapCarrier{}
	prop.Inject(ctx, c)
	return c["traceparent"]
}

// FromTraceParent returns ctx carrying the remote span context in tp, so a
// consumer's span becomes a child of the event's writer.
func FromTraceParent(ctx context.Context, tp string) context.Context {
	if tp == "" {
		return ctx
	}
	return prop.Extract(ctx, propagation.MapCarrier{"traceparent": tp})
}

// Tracer returns the Flyerbase tracer for a component.
func Tracer(component string) trace.Tracer {
	return otel.Tracer("github.com/ns-consult/flyerbase/" + component)
}

// WithMetrics serves GET /metrics from MetricsHandler and passes every other
// request to h, for services whose handler owns the whole listener.
func WithMetrics(h http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", MetricsHandler())
	mux.Handle("/", h)
	return mux
}
