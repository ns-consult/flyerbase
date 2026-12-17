# Functions

A function is an HTTP service that receives events as CloudEvents. It runs on
Knative Serving; the Flyerbase dispatcher delivers events to it
([ADR-0006](adr/0006-trigger-dispatcher.md)). Functions can be written in any
language, and from source they are built with Cloud Native Buildpacks
([ADR-0008](adr/0008-functions-from-source.md)).

This page is the contract. The `Function` resource that declares a function
and its trigger is issue #18; the dispatcher is
[`internal/dispatch`](../internal/dispatch), served by
[`cmd/flyerbase-dispatcher`](../cmd/flyerbase-dispatcher).

## Request

`POST /`, CloudEvents 1.0 over HTTP in binary mode:

- every attribute and extension is a `ce-` header: `ce-id`, `ce-type`,
  `ce-source`, `ce-subject`, `ce-time`, and the Flyerbase extensions such as
  `ce-authtype`, `ce-authid`, `ce-correlationid`, `ce-causationid`, `ce-hops`,
  `ce-sequence`, `ce-rulesetrevision`, `ce-onbehalfof`;
- `Content-Type` is the event's `datacontenttype`, and the body is its `data`;
- `traceparent` continues the trace of the write that caused the event;
- `Flyerbase-Delivery-Attempt` (from 1), `Flyerbase-Stream-Sequence` and
  `Flyerbase-Trigger` describe the delivery.

Delivery is at least once. A function must be idempotent on `ce-id`.

## Response

| Response | Result |
|---|---|
| 2xx | Done |
| 5xx, 408, 429, timeout, connection error | Retried with backoff (1 s, 5 s, 30 s by default), honoring `Retry-After` up to 5 minutes |
| Any other 4xx | Dead-lettered at once |

The response body is ignored. A function writes back through the Data API
with its own identity, so every write it makes is authorized and logged, and
carries the event it reacted to as its cause.

## Dead letters

An event is dead-lettered when the function rejects it, when retries run out
(5 attempts by default), when it cannot be parsed, or when its chain is
already `event.MaxHops` (16) deep, because anything the function wrote in
response would be over the limit. Dead letters go to the stream
`FB_{P}_{E}_DLQ` on `fb.{project}.{env}.dlq.{trigger}`, kept 14 days, with
headers `Flyerbase-Reason` (`rejected`, `retries-exhausted`, `unparseable`,
`too-many-hops`), `Flyerbase-Status`, `Flyerbase-Attempts`,
`Flyerbase-Source-Stream` and `Flyerbase-Source-Sequence`, so each one can be
inspected and redriven.

## Triggers

Each trigger is a durable JetStream consumer on the commit log (or another
event stream) whose subject filter is the compiled path pattern, so NATS does
the matching: `posts/{id}` becomes `fb.{p}.{e}.db.{d}.doc.posts.*` and never
sees `posts/p1/comments/c1`. A trigger can also list event types.

| Setting | Default | |
|---|---|---|
| `maxDeliver` | 5 | attempts before dead-lettering |
| `backoff` | 1s, 5s, 30s | delay before retry n; the last repeats |
| `timeout` | 30s | per attempt |
| `concurrency` | 20 | in flight per dispatcher replica |
| `maxAckPending` | `concurrency` | in flight across all replicas: the function's total budget |
| `ordered` | false | one event at a time, in log order, retries included |

Until the controller exists, `flyerbase-dispatcher -config triggers.json`
reads triggers from a file and reloads it when it changes:

```json
{"triggers": [{"name": "publish-events", "stream": "FB_DEMO_DEV_DB_DEFAULT",
  "filter": "fb.demo.dev.db.default.doc.events.*",
  "types": ["dev.flyerbase.document.v1.updated"],
  "url": "http://publisher.fb-demo-dev.svc.cluster.local", "timeout": "15s"}]}
```

Changing a trigger keeps its consumer's position; removing it deletes the
consumer.

## Metrics

`flyerbase.dispatch.deliveries` and `flyerbase.dispatch.latency` by trigger
and outcome, and `flyerbase.dispatch.dead_letters` by trigger and reason, on
`/metrics`. Each delivery is a span named `dispatch.deliver`, a child of the
writer's span.
