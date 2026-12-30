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
| `FLYERBASE_LOG_FORMAT` | `text` for [log lines](#logs) in Go's text format instead of JSON. |
| `GET /metrics` | Prometheus metrics on every service's HTTP port. |

## Logs

Each service of the platform writes one JSON object per line to standard error, where the
cluster picks it up:

```json
{"time":"2026-12-30T16:40:12.031Z","severity":"WARNING","message":"query: rules filter returned a denied document","service":"flyerbase-data","path":"posts/p1","trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","span_id":"00f067aa0ba902b7"}
```

| Field | Meaning |
|---|---|
| `time` | When it was written |
| `severity` | `DEBUG`, `INFO`, `WARNING` or `ERROR` |
| `message` | What happened. It is the same text each time, so that lines can be counted and alerted on; what differs is in the other fields |
| `service` | `flyerbase-data`, `flyerbase-rules` and so on |
| `trace_id`, `span_id` | [The trace](#one-trace-from-write-to-readable) of the request or event that the line is about. Lines about nothing in particular, such as those at start, have none |

Google Cloud Logging takes over `severity`, `message` and `time` as they are and keeps the
rest in `jsonPayload`, so `jsonPayload.service="flyerbase-data" AND severity>=WARNING` is a
query for a log-based metric. On the command line:

```sh
kubectl -n fb-{project}-{env} logs deploy/flyerbase-data | jq -c 'select(.severity == "ERROR")'
```

With `FLYERBASE_LOG_FORMAT=text` a service writes Go's own text format, which is easier to
read in a terminal. The console and the services of the shared problems board always do.
What your functions write is up to them ([functions](functions.md)).

## Metrics

| Metric | Meaning |
|---|---|
| `flyerbase_projection_applied_sequence` | Highest log sequence applied, per stream and generation |
| `flyerbase_projection_index` | 1 for each declared composite index of the live generation, with its `state` ([data API](data-api.md#queries)) |
| `flyerbase_projection_lag_seconds` | Time from an event's creation to being readable in the projection |
| `flyerbase_projection_pending` | Events that the live projection hasn't applied yet, per stream |
| `flyerbase_stream_leader` | 1 if the stream has a leader, and 0 if it takes no writes |
| `flyerbase_stream_replicas`, `flyerbase_stream_replicas_current` | Copies that a stream should have, and those that are up to date |
| `flyerbase_commitlog_last_sequence` | The newest event's sequence, per stream |
| `flyerbase_dispatch_deliveries_total`, `flyerbase_dispatch_latency_seconds`, `flyerbase_dispatch_dead_letters_total` | Events given to functions, how long they took, and those given up on, by `trigger` ([functions](functions.md#metrics)) |
| `flyerbase_tasks_waiting`, `flyerbase_tasks_in_progress`, `flyerbase_tasks_waiting_age_seconds` | Tasks of each `queue`, and for how long the oldest one has waited |
| `flyerbase_schedule_overdue_seconds`, `flyerbase_schedule_last_fired_timestamp_seconds` | How late each `schedule` is, and when it last fired |
| `flyerbase_commitlog_stream_size_bytes`, `flyerbase_commitlog_stream_messages` | Size of each commit log stream |
| `flyerbase_jetstream_storage_used_bytes`, `flyerbase_jetstream_storage_limit_bytes` | JetStream file storage in use and available ([compaction](archive.md#compaction)) |
| `flyerbase_commitlog_compacted_sequence`, `flyerbase_commitlog_compacted_events_total` | Compaction floor and events removed, per stream |
| `flyerbase_archive_archived_sequence` | Highest archived sequence, per stream |
| `flyerbase_archive_age_seconds` | How far the archive is behind its stream: time since it last held every event |
| `flyerbase_archive_newest_event_timestamp_seconds` | When the newest archived event was written, per stream |
| `flyerbase_state_backup_age_seconds` | Time since a stream's copy ([everything else in NATS](archive.md)) last held all of it |
| `barman_cloud_cloudnative_pg_io_last_available_backup_timestamp`, `barman_cloud_cloudnative_pg_io_last_failed_backup_timestamp` | Last Postgres base backup that worked and that failed (0 for none), with `postgres.backup.enabled` |
| `barman_cloud_cloudnative_pg_io_first_recoverability_point` | The earliest time Postgres can be restored to |
| `cnpg_pg_stat_archiver_last_archived_time`, `cnpg_pg_stat_archiver_last_failed_time` | Last WAL segment that Postgres archived, and that it failed to |
| `flyerbase_model_tokens_total` | Tokens of the model calls the [model gateway](agents.md#model-gateway) got an answer to, by `agent`, `model` (the Model resource), `provider_model` and `type` (`input` or `output`) |
| `http_server_*` | Request duration and size from `otelhttp`, per service |

Projection lag of about 50 ms p99 is the line set in the commit-path spike.

## Alerts

[`deploy/observability/prometheus/alerts.yml`](../deploy/observability/prometheus/alerts.yml)
holds the alerting rules Prometheus loads. [Alertmanager sends them](#sending-alerts). Each names
its runbook in [operations](operations.md) as `runbook_url`. `critical` is for what
users notice now or soon, `warning` for what can wait until morning.

| Alert | Fires when |
|---|---|
| `FlyerbaseJetStreamStorageHigh` | JetStream storage is over 75% full for 15 minutes |
| `FlyerbaseJetStreamStorageCritical` | It is over 90% full; JetStream refuses writes at 100% |
| `FlyerbaseArchiveBehind` | The archive has not moved for 30 minutes while the stream changed |
| `FlyerbaseCompactionStalled` | Compaction has not advanced for 6 hours although the archive has |
| `FlyerbaseArchiveStale` | The archive is more than 30 minutes behind its stream |
| `FlyerbaseStateBackupStale` | The copy of a changed stream is more than 2 hours old |
| `FlyerbaseBackupUnreported` | The process that makes these copies has been gone for 30 minutes |
| `FlyerbasePostgresBackupFailed` | The last base backup failed |
| `FlyerbasePostgresBackupStale` | There has been no base backup for 26 hours, or never one |
| `FlyerbasePostgresWALArchiveFailing` | Postgres has failed to archive its WAL for 15 minutes |
| `FlyerbaseStreamWithoutLeader` | A stream has had no leader for 2 minutes, so it takes no writes |
| `FlyerbaseStreamCopyMissing` | A stream has had too few copies up to date for 10 minutes, mostly because a NATS server is down |
| `FlyerbaseProjectionStuck` | There are events to apply, and none was for 10 minutes |
| `FlyerbaseProjectionLag` | 1% of writes take over 5 seconds to show in reads, for 10 minutes |
| `FlyerbasePostgresDown` | Postgres in a running instance hasn't answered for 5 minutes |
| `FlyerbasePostgresFailover` | Another instance became the primary in the last 10 minutes |
| `FlyerbasePostgresReplicaBehind` | A replica has been over a minute behind for 5 minutes |
| `FlyerbaseServiceErrors` | Over 5% of a service's answers, and more than 10, are 5xx for 5 minutes |
| `FlyerbaseServiceDown` | A running pod hasn't answered Prometheus for 5 minutes |
| `FlyerbaseContainerCrashLoop` | A container crashes again and again, for 5 minutes |
| `FlyerbaseContainerOutOfMemory` | A container used more memory than it may, and was started again |
| `FlyerbasePodNotStarting` | A pod has not started for 15 minutes |
| `FlyerbaseEventsDeadLettered` | A trigger gave up on an event in the last 15 minutes |
| `FlyerbaseTasksWaiting` | The oldest task of a queue has waited for over 30 minutes |
| `FlyerbaseScheduleLate` | A schedule should have fired over 3 minutes ago |
| `FlyerbaseCertificateNotRenewed` | A certificate should have been renewed over 6 hours ago |
| `FlyerbaseCertificateExpiring` | Such a certificate ends in less than 3 days |

The ones about Postgres need `cnpg` metrics, and the ones about certificates need
cert-manager's. Prometheus finds both by their pods' annotations.

The limits for the age of a backup are the numbers in the first three rules
of the group `flyerbase-backups`. Set the one for Postgres to a little more
than the time between two runs of `postgres.backup.schedule`. After a change
run `hack/check-alerts.sh`, which also runs the rules' tests.

### Sending alerts

Prometheus sends alerts to the Alertmanager in its namespace, if there is one.
[`deploy/observability/alertmanager`](../deploy/observability/alertmanager) is one that
posts them to a webhook, such as that of a paging service. Put the address into a file of
its own, since who has it can send you messages:

```sh
kubectl -n observability create secret generic alert-receiver --from-file=url=address.txt
kubectl apply -k deploy/observability/alertmanager         # Alertmanager's own JSON
kubectl apply -k deploy/observability/alertmanager-slack   # or messages for Slack
```

With Argo CD, move [`deploy/argocd/alerting/alerting.yaml`](../deploy/argocd/alerting/alerting.yaml)
one folder up instead of the last two. A critical alert goes out after 10 seconds and again every 2
hours, a warning after 30 seconds and every 12. All that is wrong with an environment
comes in one message, and what follows from a cause that is known already is left out. To
send them elsewhere, change `alertmanager.yml`
([its receivers](https://prometheus.io/docs/alerting/latest/configuration/)).

To see that it arrives, send one yourself:

```sh
kubectl -n observability exec deploy/alertmanager -- amtool \
  --alertmanager.url=http://localhost:9093 alert add test severity=critical namespace=test
```

If Prometheus itself is down, nobody sends anything. Have something outside of the
cluster ask for `/-/healthy` of Prometheus, or for a page of yours.

### Pods that crash

Only Kubernetes knows of a container that crashes or has no memory left.
`kubectl apply -k deploy/observability/kube-state-metrics` has it tell Prometheus. If the
cluster runs kube-state-metrics already, Prometheus finds that one by its label
`app.kubernetes.io/name`.

## Dashboard

[`deploy/observability/dashboards/flyerbase.json`](../deploy/observability/dashboards/flyerbase.json)
shows writes, reads, errors, answer times, projection lag, log storage, and each function's
invocations and failures. In Grafana, take Dashboards, New, Import, and choose the
Prometheus above as its source. It needs no plugin.

## Objectives

What to promise is yours to choose. These are a start for an environment with three NATS
servers and two instances of Postgres, counted over 30 days. Keep that many days of
metrics: the Prometheus in this repository keeps two.

| Objective | Target | A month allows |
|---|---|---|
| The Data API answers without a server error | 99.9% of requests | 1 in 1,000, or 43 minutes of all |
| A write shows in reads and queries within a second | 99% of writes | 1 in 100 |
| An event gets to its function, with its retries | 99.9% of events | 1 in 1,000 |

The Data API, as a share from 0 to 1:

```promql
1 - sum by (namespace) (increase(http_server_request_duration_seconds_count{service="flyerbase-data", http_response_status_code=~"5.."}[30d]))
  / sum by (namespace) (increase(http_server_request_duration_seconds_count{service="flyerbase-data"}[30d]))
```

From write to read:

```promql
sum by (namespace) (increase(flyerbase_projection_lag_seconds_bucket{le="1"}[30d]))
  / sum by (namespace) (increase(flyerbase_projection_lag_seconds_count[30d]))
```

Delivery to functions. An event that a function rejects counts against it, so look at one
`trigger` to tell a fault of the platform from one of the function:

```promql
sum by (namespace, trigger) (increase(flyerbase_dispatch_deliveries_total{outcome="delivered"}[30d]))
  / (sum by (namespace, trigger) (increase(flyerbase_dispatch_deliveries_total{outcome="delivered"}[30d]))
    + (sum by (namespace, trigger) (increase(flyerbase_dispatch_dead_letters_total[30d])) or 0 * sum by (namespace, trigger) (increase(flyerbase_dispatch_deliveries_total{outcome="delivered"}[30d]))))
```

A write that got a `504` may have been made. It counts as an error here, since the
client can't know. Requests that never reached the service, because the edge or the
network was down, are in none of these.
