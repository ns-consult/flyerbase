# Observability

Flyerbase uses OpenTelemetry for traces and Prometheus for metrics. Code lives in
[`internal/telemetry`](../internal/telemetry). The collector config is
[`deploy/observability/otel-collector.yaml`](../deploy/observability/otel-collector.yaml).

## One trace from write to readable

A trace continues through the event log:

1. The gateway and the Data API accept a W3C `traceparent` from the client, or
   start a new trace.
2. The Data API's `dataapi.write` span calls the rules engine (`rules.evaluate`)
   over instrumented HTTP. It then writes its own span context into the event's
   `traceparent` before appending to the log.
3. Every consumer starts its span as a child of that span. The materializer
   records one `projection.materialize` span per event, covering the batch
   transaction that made the write readable. Functions do the same (#18).

`TestOneTraceFromWriteToReadable` in `internal/dataapi` checks this. The write,
rules and materializer spans share one trace, and the materializer span is a
child of the write.

## Configuration

| Setting | Effect |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Where traces go, normally the collector (`http://otel-collector:4318`). Unset means traces are created but not exported. |
| `GET /metrics` | Prometheus metrics on every service's HTTP port. |

## Metrics

| Metric | Meaning |
|---|---|
| `flyerbase_projection_applied_sequence` | Highest log sequence applied, per stream and generation |
| `flyerbase_projection_lag_seconds` | Time from an event's creation to being readable in the projection |
| `http_server_*` | Request duration and size from `otelhttp`, per service |

Projection lag above about 50 ms p99 is the line set in the commit-path spike.
Alert on it.
