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
| `reset` | The gateway could not keep the view (for example the projection did not catch up in time). Reconnect without a resume token to get a fresh snapshot. |
| `expired` | The listener reached its maximum duration (`-max-duration`, one hour by default). Reconnect with a fresh token and resume. |

**Resuming.** Reconnect with `Last-Event-ID: <id>` (or `?resumeAfter=<id>`). If
nothing the listener follows was written after that sequence, the gateway sends
no snapshot and continues. Otherwise, or if the commit log no longer holds the
sequence after it, it sends a new snapshot, which replaces the client's view.

**Transactions.** Changes from one batch or transaction share a `transactionId`
and arrive together, with consecutive ids.

## How a change is decided

The gateway follows the database's commit log from the snapshot's `readAt`, with
a JetStream ordered consumer filtered to the collection's subjects (or the one
document's subject). It keeps each listener's view: the documents in it, in
query order, with their versions. A version of a document is **in view** when it
matches the query and the rules allow the caller to `list` it (`get` for a
document listener). For each event the gateway updates the view and sends the
difference: `added` for a document that entered it, `modified` for one that
changed in it, `removed` for one that left. Changes caused by one event share
that event's id, with removals first.

The query is matched in memory by `query.Match`, and ordered by `query.Compare`,
both with the same semantics as the SQL the Data API runs; tests check that they
agree with Postgres. When a document is ordered by an array or object value,
which only the database orders, the gateway reads the view again from the
projection instead.

**Limit windows.** A query listener holds the query's `limit` (100 by default).
A document that sorts into a full window pushes the last one out (`removed`); one
that sorts past its end is not sent. When a document leaves a window that had
more results behind it, the gateway reads the next documents from the
projection, at or after the event's sequence, and sends them as `added`. A
document that would land last in a full window, while more results may follow,
is checked against the projection the same way, since an unseen document could
sort before it.

**Rules changes.** Each rules decision reports the ruleset revision. When it
differs from the one the listener saw before, documents that did not change may
have entered or left the view, so the gateway reads the view again under the new
rules and sends the difference. The listener stays open.

## Limits of this version

- Tokens are checked when a listener opens. `-max-duration` bounds how long a
  revoked or expired token keeps a stream open. In-band token refresh comes with
  the WebSocket transport (#108).
- A ruleset change is noticed at the next event that the listener's subjects
  carry, not at the moment of release.
- The view lives in the gateway replica that serves the listener; a reconnect to
  another replica rebuilds it from the projection.
- WebSocket transport and the web SDK's offline cache come next (#108, #105).
