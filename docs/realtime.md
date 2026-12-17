# Realtime listeners

The realtime gateway streams a query's or a document's changes to clients. Code
lives in [`internal/realtime`](../internal/realtime) and
[`cmd/flyerbase-realtime`](../cmd/flyerbase-realtime). The design choice to build
this protocol over the commit log, rather than adopt a Postgres sync engine, is
[ADR-0010](adr/0010-sync-protocol.md).

## Protocol

Server-sent events over HTTP. The client sends its bearer token in the
`Authorization` header, so use a `fetch`-based SSE client: the browser's
`EventSource` cannot set headers.

| Request | Listens to |
|---|---|
| `GET /v1/listen?query={json}` | A structured query, in the same JSON as `POST /v1/query` ([Data API](data-api.md#queries)), URL encoded. |
| `GET /v1/listen?doc=posts/p1` | One document. |

Every event's `id` is a log sequence. The events are:

| Event | Data |
|---|---|
| `snapshot` | `{documents, readAt, nextCursor}`: the current results, consistent with log sequence `readAt`. For a query this is its first page. |
| `change` | `{type, path, data, version, eventId, transactionId}`. `type` is `added`, `modified` or `removed`; `data` is absent for `removed`. |
| `sync` | `{position}`, sent when the listener is idle, so the client's resume token keeps up with the log. |
| `reset` | The ruleset changed. Reconnect without a resume token to get a fresh snapshot. |
| `expired` | The listener reached its maximum duration (`-max-duration`, one hour by default). Reconnect with a fresh token and resume. |

**Resuming.** Reconnect with `Last-Event-ID: <id>` (or `?resumeAfter=<id>`). If
the commit log still holds the sequence after it, the gateway skips the snapshot
and replays the changes from there. Otherwise it sends a new snapshot.

**Transactions.** Changes from one batch or transaction share a `transactionId`
and arrive together, with consecutive ids.

## How a change is decided

The gateway follows the database's commit log from the snapshot's `readAt`, with
a JetStream ordered consumer filtered to the collection's subjects (or the one
document's subject). Each document event carries the old and the new data. A
version is **in view** when it matches the query and the rules allow the caller
to `list` it (`get` for a document listener):

| Old version in view | New version in view | Change |
|---|---|---|
| no | yes | `added` |
| yes | yes | `modified` |
| yes | no | `removed` |
| no | no | nothing |

The query is matched in memory by `query.Match`, which has the same semantics as
the SQL the Data API runs; a test checks the two agree. The rules are asked about
each version, so a document that stops being visible to the caller is `removed`,
even though it still exists. Because the decision needs only the event, the
gateway holds no state between events and any replica can serve any listener.

## Limits of this first version

- A query listener's `limit` applies to the snapshot only. Later changes are sent
  for every matching document; the client keeps its view sorted and trimmed.
- Rules are evaluated with the current ruleset. When a decision reports a
  different ruleset revision from earlier in the stream, the gateway sends
  `reset` and closes, because documents that did not change may have entered or
  left the view.
- Tokens are checked when a listener opens. `-max-duration` bounds how long a
  revoked or expired token keeps a stream open.
- WebSocket transport and the web SDK's offline cache come next (#23).
