# Spike: Knative NATS broker versus a thin dispatcher for triggers

Issue: #9. Settles open decision 4 in [the spec](../../docs/architecture/spec.md#16-decisions).
Decision recorded in [ADR-0005](../../docs/adr/0005-trigger-dispatcher.md).

## Verdict

**Use the thin dispatcher as the trigger path. Keep functions as Knative
Services.** Both paths delivered every event through every failure we threw at
them, in Go, TypeScript and Python, with the same retry and backoff behaviour.
The dispatcher wins on fit, not on robustness:

1. **It reads the commit log itself.** The Knative NATS broker only reads its own
   stream. Feeding it the commit log takes either an extra copy hop through its
   HTTP ingress or a stream source with a subject transform that its config API
   does not expose. Either way every event is stored twice.
2. **NATS does the path matching.** Each dispatcher trigger is a consumer whose
   filter subject is the compiled path pattern (`posts/{id}` becomes
   `...doc.posts.*`), so a trigger only receives its own events. Every Knative
   trigger consumer reads every event in the broker and filters in the filter pod,
   so cost grows with triggers times events, and `posts/{id}` needs a CESQL
   expression to exclude subcollections.
3. **No silent drops.** The broker sends a non-retriable failure (a 4xx other than
   408 or 429) on the first attempt straight to `Term` without visiting the dead
   letter sink, so the event is gone. The spec requires every failed event to be
   inspectable and redrivable. The dispatcher dead-letters it into a JetStream
   stream with the reason, status, attempt count and source sequence.
4. **Half the latency, a sixth of the moving parts.** p50 2 to 3 ms against 5 to
   6 ms. One 365-line Go binary (8 MiB per replica) against seven Knative Eventing
   and broker deployments (about 113 MiB), one of which has to be built from source.
5. **Things only we need.** Hop limit enforcement, ordered delivery per trigger,
   delivery-attempt headers, and a total concurrency budget per function.

What the dispatcher costs us: we own it. The spike found one real bug class in
it (a 30 s stall after a consumer leader change with default pull settings, fixed
below) and the controller in #18 must now own trigger wiring that Knative's
`Trigger` and `EventPolicy` would have given us.

The spec's reopen condition for the default was "test the alpha NATS broker under
failure". It passed the failure tests. It lost on the commit-log fit, filtering
cost and the 4xx drop.

## What ran

A single-node k3s 1.33 cluster inside the spike container (kind could not nest
containers there), with a three-node NATS 2.15.3 JetStream cluster, Knative
Serving and Eventing 1.24, Kourier, and eventing-natss `knative-v1.24.1` built
with `ko` from source (the release ships only the channel manifest). Knative 1.24
requires Kubernetes 1.35, so every Knative deployment ran with
`KUBERNETES_MIN_VERSION=1.33.0`; the repository's dev cluster (#46) runs 1.36 and
does not need this.

```text
loadgen ──commitlog.Append──▶ FB_ACME_PROD_DB_DEFAULT (R3, the commit log)
                                 │
     ┌───────────────────────────┴───────────────────────────────┐
     │ Path B: dispatcher (2 replicas, KEDA 1..5)                 │ Path A: Knative
     │ consumer per trigger, filter fb.acme.prod.db.default.      │ stream source + subject transform
     │ doc.posts.* , type check, POST binary CloudEvent           │ (or the bridge, deploy/bridge.yaml)
     ▼                                                            ▼
 fn-{go,node,python}-disp                     KN_BROKER_SPIKE__COMMITS ─▶ broker filter ─CESQL─▶
                                                                          fn-{go,node,python}-kn
```

`loadgen` writes with the real `internal/commitlog` and `internal/event`, so both
paths read exactly what the Data API appends. Each function logs the time from the
event's `time` (set just before the commit) to receipt. All functions run with
`min-scale: 1`, so cold starts are not in these numbers; cold starts are the same
on both paths because both deliver to the same Knative Services.

## Results

### Latency, 3,000 events at 100 per second, no faults

| Function | Dispatcher p50 / p99 / max (ms) | Knative broker p50 / p99 / max (ms) |
|---|---|---|
| Go | 2.4 / 7.5 / 14.7 | 5.3 / 12.3 / 35.3 |
| TypeScript | 3.0 / 9.0 / 16.0 | 5.0 / 13.0 / 34.0 |
| Python | 3.2 / 9.6 / 25.0 | 5.8 / 13.5 / 36.6 |

With the bridge hop instead of the stream source the Knative p50 was 6.5 to 7 ms.
At 400 events per second (6,000 events, CPU-bound four-core sandbox) the
dispatcher p50 was 9 to 12 ms and the broker 21 to 26 ms. No losses or duplicates
in any of these runs.

### Filters

`posts/{id}` with `type = document.v1.created`, while also writing
`posts/{id}/comments/c1` for each post. Both paths delivered every post and no
comment. Dispatcher: subject filter `fb.acme.prod.db.default.doc.posts.*` plus a
type check. Knative: `cesql: type = '…created' AND subject LIKE 'documents/posts/%'
AND NOT (subject LIKE 'documents/posts/%/%')`, since an exact or prefix filter on
`subject` cannot express a single path segment.

### Failures

Each chaos run commits 3,000 events at 100 per second and injects the fault 10 s in.
"Lost" is checked against the consumers' ack floors and the dead letter stores,
not only the function logs.

| Fault | Dispatcher | Knative broker |
|---|---|---|
| Function returns 500 | 5 attempts at 0, 1, 2, 4, 8 s, then dead letter stream | Same timings (retry 4, exponential PT1S), then dead letter sink |
| Function returns 503 twice, then 200 | Delivered on attempt 3 | Delivered on attempt 3 |
| Function returns 422 | Dead-lettered at once, no retry | **Dropped**: terminated with no dead letter |
| All six function pods force-killed | No loss; p99 1.5 to 2 s while pods restart | No loss; same |
| Dispatcher, both replicas killed | No loss; in-flight events redelivered after AckWait (max 15 s), 0 duplicates | n/a |
| One dispatcher replica killed | No visible effect (max 22 ms) | n/a |
| Broker filter pod killed | n/a | No loss, 1 to 2 duplicates; **about 12 s stall**: the new pod waits out the old leader lease, and in-flight events wait out AckWait (max 30 s) |
| Leader step-down of both streams and every consumer | No loss. **Default pull settings stalled two triggers for up to 30 s**; with `PullExpiry 5s, PullHeartbeat 1s` max 2.1 s | No loss, max 0.84 s (its fetch loop uses 200 ms fetches) |
| NATS server `nats-0` force-killed | No loss; events whose ack was in flight redelivered after AckWait (max 15 s) | No loss, max 0.78 s |

### Scaling

With functions that take 2 s per event, 1,500 events at 500 per second: KEDA's
`nats-jetstream` scaler took the dispatcher from 2 to 5 replicas in 20 s and the
backlog drained in about 40 s. The broker, with its defaults (one filter replica,
20 in flight per trigger, no lag-based scaling), took 150 s. That is tuning, not a
limit, but the broker filter only scales by hand.

`MaxAckPending` caps in-flight events across all replicas of a consumer, so
adding dispatcher replicas only helps when it is above the per-replica
concurrency. The dispatcher config separates the two: `concurrency` per replica,
`maxAckPending` as the function's total budget.

### Footprint

| | Dispatcher | Knative Eventing with the NATS broker |
|---|---|---|
| Deployments | 1 | 7 (eventing controller and webhook, job sink, request-reply, broker controller, ingress, one filter per broker) |
| Memory, working set | 8 MiB per replica | about 113 MiB |
| Code we own | 365 lines | none, but built from source; 4,800 lines in the broker packages |

## Function contract (input for #18)

All three functions are plain HTTP servers using their language's CloudEvents SDK
(Go `sdk-go` 2.16, TypeScript `cloudevents` 10, Python `cloudevents` 2.2). None
knows about NATS, Knative or the dispatcher. The same images served both paths
unchanged, so this contract is language-neutral and path-neutral:

- **Request.** `POST /`, CloudEvents 1.0 HTTP binary mode: every attribute and
  extension as a `ce-` header, `Content-Type` from `datacontenttype`, the body is
  `data`. Flyerbase extensions arrive as `ce-authtype`, `ce-authid`,
  `ce-correlationid`, `ce-hops` and so on. W3C `traceparent` is also set as a plain
  header.
- **Delivery headers** (dispatcher): `Flyerbase-Delivery-Attempt` (1-based) and
  `Flyerbase-Stream-Sequence`. Functions must be idempotent on `ce-id`; delivery
  is at least once.
- **Response.** 2xx acks. 5xx, 408, 429 and timeouts retry with backoff, honouring
  `Retry-After` up to a cap. Any other 4xx is a permanent failure and goes to the
  dead letter stream at once. A response body is ignored: functions write back
  through the Data API with their own workload identity, so every write is
  authorized and logged; a reply event is never injected into the log.
- **Python SDK note.** `cloudevents` 2.x moved the HTTP binding to
  `cloudevents.core.bindings.http`; the 1.x `cloudevents.http.from_http` import
  no longer exists. Templates should pin 2.x and use the new module.
- **Logging note.** A threaded Python server must serialise its log writes; the
  first Python run glued 193 of 3,000 JSON lines together.

## Run it

Needs a cluster with NATS (three replicas, JetStream), Knative Serving and Eventing,
and for path A the eventing-natss broker built with `ko`. Images are
`spike/dispatcher:dev`, `spike/fn-{go,node,python}:dev`:

```sh
docker build -t spike/dispatcher:dev -f spikes/triggers/Dockerfile.dispatcher .
docker build -t spike/fn-go:dev -f spikes/triggers/functions/go/Dockerfile .
docker build -t spike/fn-node:dev spikes/triggers/functions/node
docker build -t spike/fn-python:dev spikes/triggers/functions/python
cd spikes/triggers
kubectl apply -f deploy/functions.yaml -f deploy/broker.yaml
./loadgen.sh -n 1                       # creates the commit log stream
kubectl apply -f deploy/dispatcher.yaml # and deploy/keda.yaml if KEDA is installed
./chaos-stepdown.sh                     # optional, see below
./latency.sh 3000 100                   # baseline
./latency.sh 3000 100 10 ./chaos-stepdown.sh
./loadgen.sh -n 1 -mode 5xx             # also 4xx, flaky, slow
```

Path A needs the broker stream to read the commit log. Either apply
`deploy/bridge.yaml`, or add a source to the broker's stream once the broker exists
(the broker controller left it in place across reconciles and a restart):

```json
"sources": [{"name": "FB_ACME_PROD_DB_DEFAULT",
  "subject_transforms": [{"src": "fb.acme.prod.db.default.doc.>",
                          "dest": "spike.commits._knative_broker.commitlog.>"}]}]
```

## Files

| Path | What |
|---|---|
| `cmd/dispatcher` | The thin dispatcher |
| `cmd/loadgen` | Commits document events with `internal/commitlog` |
| `functions/{go,node,python}` | The same function in three languages |
| `deploy/` | Functions, broker and triggers, dispatcher, bridge, KEDA |
| `latency.sh`, `stats.py`, `chaos-stepdown.sh`, `loadgen.sh` | Harness |
