# Observability

Flyerbase uses OpenTelemetry for traces and Prometheus for metrics. Code lives in
[`internal/telemetry`](../internal/telemetry). An OpenTelemetry Collector
[sends both on](#sending-traces-and-metrics-elsewhere) to a service outside the cluster.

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
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Where traces go, normally [the collector](#sending-traces-and-metrics-elsewhere). Unset means traces are created but not exported. The chart sets it from `otlpEndpoint`. |
| `OTEL_METRICS_EXPORTER` | `otlp` sends the metrics there too, every minute. The chart sets it with `otlpMetrics: true`. |
| `FLYERBASE_LOG_FORMAT` | `text` for [log lines](#logs) in Go's text format instead of JSON. |
| `GET /metrics` | Prometheus metrics on every service's HTTP port. |

## Sending traces and metrics elsewhere

[`deploy/observability/collector`](../deploy/observability/collector) is an OpenTelemetry
Collector that takes what the services send and gives it to a service outside the cluster. It
isn't on by default. Say in a Secret where to send:

**Grafana Cloud**, or any other service that takes OTLP over HTTP. Grafana Cloud shows the
address and the token under "OpenTelemetry" in the stack's details; the header is `Basic` and
the base64 of `{instance id}:{token}`.

```sh
kubectl create namespace observability --dry-run=client -o yaml | kubectl apply -f -
kubectl -n observability create secret generic otel-backend \
  --from-literal=BACKEND_ENDPOINT=https://otlp-gateway-prod-us-central-0.grafana.net/otlp \
  --from-literal=BACKEND_AUTHORIZATION="Basic $(printf %s "$INSTANCE_ID:$TOKEN" | base64 -w0)"
kubectl apply -k deploy/observability/collector
```

**Google Cloud**, where traces go to Cloud Trace and metrics to Cloud Monitoring through the
[Telemetry API](https://docs.cloud.google.com/stackdriver/docs/reference/telemetry/overview).
On GKE with Workload Identity Federation there is no key to keep: give the collector's service
account the two roles that it needs.

```sh
gcloud services enable telemetry.googleapis.com --project "$PROJECT"
for role in telemetry.writer serviceusage.serviceUsageConsumer; do
  gcloud projects add-iam-policy-binding "$PROJECT" --role "roles/$role" --condition=None \
    --member "principal://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/$PROJECT.svc.id.goog/subject/ns/observability/sa/otel-collector"
done
kubectl -n observability create secret generic otel-backend --from-literal=GOOGLE_CLOUD_PROJECT="$PROJECT"
kubectl apply -k deploy/observability/collector-google-cloud
```

With Argo CD, make the Secret and move
[`deploy/argocd/collector/collector.yaml`](../deploy/argocd/collector/collector.yaml) one folder
up instead of the last command. Then point the environment at the collector, in its values:

```yaml
otlpEndpoint: http://otel-collector.observability:4318
otlpMetrics: true
```

- Each span and metric has the `project` and `env` of the namespace that it comes from,
  `service.name`, `service.namespace` and `service.instance.id` (the pod).
- `TRACES_PERCENT` in the Secret keeps that share of the traces, such as `10`. A trace is kept
  or left out as a whole. Restart the collector after a change of the Secret.
- `otlpMetrics` sends what the services of the environment measure themselves. The metrics of
  Postgres, NATS and Knative stay with Prometheus, and so do the [alerts](#sending-alerts).
- Metrics arrive under their OpenTelemetry names, such as `flyerbase.dispatch.deliveries`, not
  as Prometheus writes them.
- Both services charge by the amount.

CI runs both configurations with the real collector against a stand-in for the backend
(`hack/check-collector.sh`), and the end-to-end check follows a write through the collector.
Neither has an account at Google Cloud or Grafana Cloud.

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
What your functions write is up to them, and the next section is about it.

### Function logs

Kubernetes deletes a pod's lines with the pod, and a function that scales to zero has none.
[`deploy/observability/logs`](../deploy/observability/logs) keeps them: a collector on each
node reads what the containers of the namespaces `fb-*` and `flyerbase-*` write, and
[VictoriaLogs](https://docs.victoriametrics.com/victorialogs/) stores it for 14 days or up to
8 GiB, whichever comes first. It isn't on by default, since many clusters send their logs
to [a log service](#logs-in-a-clouds-own-service) already.

```sh
kubectl create namespace observability --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -k deploy/observability/logs
```

With Argo CD, move [`deploy/argocd/logs/logs.yaml`](../deploy/argocd/logs/logs.yaml) one folder
up instead. Then read them:

```sh
flyerbase functions logs pay -project acme -env prod                        # the last hour, the newest 100
flyerbase functions logs pay -project acme -env prod -since 24h -severity ERROR -revision pay-00007
flyerbase functions logs pay -project acme -env prod -field code=E42 -json
flyerbase functions logs pay -project acme -env prod -builds                # what its builds wrote
```

Like this, the command reaches the store through the cluster, so it needs a kubeconfig that may
port-forward in the namespace `observability`. The store itself asks nobody who they are and
has the lines of every environment, so its NetworkPolicy lets in only pods of that namespace
and the data services of environments.

| Field | Meaning |
|---|---|
| `project`, `env` | From the labels of the namespace |
| `function`, `revision` | The `Function` and its revision. Lines of a build have `function` and `build`, the build's Job |
| `namespace`, `pod`, `container` | Where it was written. Services have only these and their own `service` |
| `_time`, `_msg` | When, and the line, or `message` (or `msg`) of a line that is a JSON object |
| `severity` | From `severity` or `level` of such a line, in capitals, with `WARNING` for `warn` |
| all others | The other fields of such a line, `order.id` for one inside another |

The fields of the first three rows come from the cluster. A program that writes one of these
names in its JSON loses that field, so it can't pass for another function.

Anything else can be asked in [LogsQL](https://docs.victoriametrics.com/victorialogs/logsql/),
with `kubectl -n observability port-forward svc/victoria-logs 9428` at
<http://localhost:9428/select/vmui>. The refusals of each kind, hour by hour:

```text
{project="acme",env="prod",function="pay"} code:* | stats by (_time:1h, code) count() as lines
```

Lines can hold personal data, and [erasure](erasure.md) doesn't reach them: write ids rather
than names. They are gone when the 14 days are over.

### Reading them without a way into the cluster

People with the permission `logs:read` can read the lines of an environment's functions with
their Flyerbase sign-in. One role has it, `admin`. Name the log store in the values of the
environment's chart, and [give the role](auth-api.md#looking-after-users) to people:

```yaml
data:
  functionLogs:
    store: http://victoria-logs.observability:9428
```

```sh
flyerbase users roles ana@example.com admin -project acme -env prod
FLYERBASE_TOKEN=... flyerbase functions logs pay -url https://api.acme.example -severity ERROR
```

The token can also come from a file, or be made from a refresh token, as
[for `flyerbase data`](data-api.md). It is `GET /v1/functions/{name}/logs` of the data service:

| Parameter | |
|---|---|
| `since` | How far back, such as `90m`. An hour, and at most 31 days |
| `limit` | The newest so many lines. 100, and at most 1,000 |
| `revision`, `severity`, `text` | As the command's flags |
| `field` | `NAME=VALUE`, up to 10 times |
| `builds` | `true` for what the builds wrote instead |

The answer is `{"lines": [{"_time": ..., "_msg": ..., ...}]}`, the newest first. Only the
lines of this environment's functions can be asked for, not those of its services. Agents,
workloads and anonymous users get 403 whatever their roles are, and taking the role from
somebody ends their access within seconds. The data service logs who read which function's
lines. Without `store`, which is the default, the path isn't
there. If your own rules use the role `admin` too, the same people can read the logs.

### Alerts on log lines

[`deploy/observability/logs-alerts`](../deploy/observability/logs-alerts) asks the store every
few minutes and gives what it finds to [Alertmanager](#sending-alerts). Its one rule is about
functions that write many errors. Add yours to `rules.yml`, such as one for refused cards, and
apply it with `kubectl apply -k deploy/observability/logs-alerts`:

```yaml
- alert: CardsRefused
  expr: '{project="acme",env="prod",function="pay"} code:=E42 | stats by (namespace, function) count() as lines | filter lines:>10'
  labels:
    severity: critical
  annotations:
    summary: "{{ $value }} cards refused in 5 minutes"
```

The query looks back by the group's `interval`. Keep `namespace` behind `by`, since
Alertmanager puts what is wrong with an environment into one message.

### Logs in a cloud's own service

Where the cluster sends its logs to a log service, the pod's labels name the function:
`flyerbase.dev/function` and `serving.knative.dev/revision`, and `flyerbase.dev/build-of` for
a build. The namespace is `fb-{project}-{env}`. On GKE with Cloud Logging:

```text
resource.type="k8s_container"
resource.labels.namespace_name="fb-acme-prod"
resource.labels.container_name="function"
labels."k8s-pod/flyerbase_dev/function"="pay"
labels."k8s-pod/serving_knative_dev/revision"="pay-00007"
severity>=ERROR
jsonPayload.code="E42"
```

A [log-based metric](https://cloud.google.com/logging/docs/logs-based-metrics) with that filter
counts the lines, and an alerting policy can watch it. A Fluent Bit that adds Kubernetes'
metadata, as on EKS with CloudWatch, has the same labels under `kubernetes.labels`, with
their dots and slashes as they are unless it is told to replace them.

## Finding out why something is stuck

An order was placed and no mail came. The data service has two tools that say how far the
work got, for a person's own agent (Claude Code, Codex or another that speaks
[MCP](https://modelcontextprotocol.io/)). They only read. Turn them on in the values of the
environment's chart:

```yaml
data:
  diagnose: true
```

| Tool | |
|---|---|
| `trace_operation` | Every document change of one operation, found by its `correlationId`, or by the `path` of a document that it changed: whether queries see it, how far each function that listens is with it (`waiting`, `given`, `finished`, `failed`, `sent again`), the last stage that worked, and what to look at next. `since` is how far back it looks: an hour, and at most `168h` |
| `list_consumers` | The functions that listen to events, the stalled ones first: how many events wait and since when, how many are tried again or were given up on, and what holds the function up |

Add it to an agent with your own access token, which lives for 15 minutes:

```sh
claude mcp add --transport http flyerbase https://api.acme.example/v1/diagnose \
  --header "Authorization: Bearer $FLYERBASE_TOKEN"
```

**Who may.** People with the permission `logs:read`, which the role `admin` has, as for
[the logs](#reading-them-without-a-way-into-the-cluster). Everybody else gets 403: agents
and functions with their own sign-in, anonymous users, people of a Firebase tenant. A token
of another environment gets 401, and the tools know only the environment that they are in.

**What they show.** Paths, versions, times, event and trace ids, names of functions, states.
Not what is in a document, who wrote it, or what a function answered beyond its status. If
your paths themselves hold personal data, such as an e-mail address, the tools show it.

**What is written down.** The data service logs each call, `"msg": "diagnostic tool"` with
`by`, `tool`, `project`, `env`, `outcome` and `ms`, also the refused ones. What was asked
for isn't in the line.

Tasks, topics and schedules aren't traced: a task says itself how far it is
(`flyerbase tasks list`), and `list_consumers` has the functions behind them. At most two
calls run at once. A trace reads up to 200,000 changes of the log and says `partial` if there
were more.

### A stalled function, step by step

A test plays this through against a real NATS server (`internal/diagnose`): an order is
written, `reserve` takes it and writes a payment, and `charge`, which listens to payments,
hangs.

1. *"Why is payments/p1 not done?"* The agent calls `trace_operation` with that path. The
   answer has both changes of the operation, though only one was asked about:

   ```text
   orders/o1    applied  reserve finished  last stage: functions finished
   payments/p1  applied  charge given      last stage: projected
     next: charge has it and isn't done: 1 of the events that it has (1) failed before and
     will be tried again (it never finished an event since NATS started): read what it
     wrote, flyerbase functions logs charge
   ```

2. *"Only this one, or all?"* `list_consumers` has `charge` first, `stalled`, with how many
   events wait behind it and since when.
3. `flyerbase functions logs charge` says why it hangs. Correct it. The events that wait
   go on by themselves.
4. Had it been given up on, `next` would name the failed event. Sending it again is a change,
   so there is no tool for it: a person runs `flyerbase functions resend ID`
   ([dead letters](functions.md#dead-letters)).

Measured with 60,000 changes of others in the same hour and everything on one machine, the first call took 0.4 seconds
and the second one 3 milliseconds. The rest is reading and thinking.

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
