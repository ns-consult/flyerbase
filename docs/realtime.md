# Realtime listeners

The realtime gateway streams a query's or a document's changes to clients. Code
lives in [`internal/realtime`](../internal/realtime) and
[`cmd/flyerbase-realtime`](../cmd/flyerbase-realtime). The design choice to build
this protocol over the commit log, rather than adopt a Postgres sync engine, is
[ADR-0010](adr/0010-sync-protocol.md).

## Protocol

Server-sent events over HTTP, one listener per stream, or a WebSocket that
carries many (see [WebSocket](#websocket)). For SSE, the client sends its bearer
token in the `Authorization` header, so use a `fetch`-based SSE client: the
browser's `EventSource` cannot set headers.

| Request | Listens to |
|---|---|
| `GET /v1/listen?query={json}` | A structured query, in the same JSON as `POST /v1/query` ([Data API](data-api.md#queries)), URL encoded. |
| `GET /v1/listen?doc=posts/p1` | One document. |

Add `&sync=progress` to either to get a `sync` each time the log moves past
the listener with nothing for it (several such moves at once give one),
rather than only on the heartbeat. A client that combines several listeners
into one point in the log, as `flyerbase-firestore` does for a Listen
stream's targets, needs that; most clients don't.

Add `&consistency=strong` to start from a snapshot that holds every write
committed before the listen, as a Firestore listen does, at the cost of
waiting for the projection to apply them. Without it (`eventual`, the
default) the snapshot is the projection as it is, and writes it had not
applied yet arrive as changes right after it. `flyerbase-firestore` asks for
it, so a `getDoc` through the Listen stream right after a commit sees it.

Add `&documents=all` to a query to follow more than a page of 1000 documents.
The query's `limit` may then be up to `-max-documents` (10,000 by default, the
chart's `realtime.maxDocuments`), and without a `limit` the listener has every
match, in one consistent snapshot. Rules see such a query without a
`context.limit`, so one that caps the size of a list refuses it. The gateway
never leaves documents out: a query with more matches, or with more than 64 MiB
in them when it is read, gets `400` with an error that gives the most it holds.
If a write brings an open listener past it, the listener gets `reset`, and the
error when it connects again. The answer has the header
`X-Flyerbase-Documents: all`, which a gateway from before this parameter doesn't
send. Each listener's documents stay in the gateway's memory, so ask for all of
them only if you need them. `flyerbase-firestore` does, because a Firestore
query without a limit has none.

Every event's `id` is a log sequence. The events are:

| Event | Data |
|---|---|
| `snapshot` | `{documents, readAt, nextCursor}`: the current results, consistent with log sequence `readAt`. For a query this is its first page. |
| `change` | `{type, path, data, types, version, eventId, transactionId, newIndex, more}`. `type` is `added`, `modified` or `removed`; `data` is absent for `removed`, and `types` names the values that are not plain JSON, as on reads ([data-api.md](data-api.md#batches-and-transactions)). `newIndex` is the document's position in the view afterwards (-1 when removed). One write, or one batch, can cause several changes: all but the last carry `more: true` and, as their id, the position before them, so a client that is cut off between them resumes without missing any. Apply them together: take every changed document out of the view, then insert the others at `newIndex`, in ascending order. |
| `sync` | `{position}`: the listener is consistent with the log up to `position`, writes it doesn't follow included. Sent on the heartbeat when the listener is idle (and with `sync=progress`, each time the log moves past it), so the client's resume token keeps up with the log. |
| `reset` | The gateway could not keep the view (for example the projection did not catch up in time). Reconnect without a resume token to get a fresh snapshot. |
| `expired` | The listener's token expired, or the listener reached its maximum duration (`-max-duration`, one hour by default), whichever came first, or the gateway is stopping, as in a deploy. Reconnect with a fresh token and resume. |

**Resuming.** Reconnect with `Last-Event-ID: <id>` (or `?resumeAfter=<id>`). If
nothing the listener follows was written after that sequence, the gateway sends
no snapshot: it sends `sync` at once and continues. Otherwise, or if the commit log no longer holds the
sequence after it, it sends a new snapshot, which replaces the client's view.

**Transactions.** Changes from one batch or transaction share a `transactionId`
and arrive together, as one set (`more` above): a listener never shows part of
a batch. The last one's id is the batch's end, also for a listener that follows
only some of the batch's documents.

## WebSocket

`GET /v1/connect` opens a WebSocket that carries any number of listeners (100 by
default, `-ws-max-listeners`). Messages are JSON text. Browsers cannot set
headers on a WebSocket, so the token travels in a message; a token in the
`Authorization` header, as on any request, also works.

| Client sends | Meaning |
|---|---|
| `{"type":"auth","token":"..."}` | Authenticate. Send it again with a fresh token before the old one expires: every open listener is re-authorized under the new token and gets only the difference, nothing closes. |
| `{"type":"listen","id":"t1","query":{...}}` | Open listener `t1` on a structured query, or `"doc":"posts/p1"` for one document. `"resumeAfter":N` resumes as `Last-Event-ID` does; `"resume":"<token>"` takes a token as a string, such as a sharded query listener's. |
| `{"type":"unlisten","id":"t1"}` | Close listener `t1`. |

The gateway answers with `{"type","target","seq","data"}` messages, where `type`
is an SSE event name (`snapshot`, `change`, `sync`, `reset`) and `seq` is the
target's resume token. On a sharded database a query listener's messages also
carry `token`, its per-shard position (`12.0.7.30`), and `seq` is then
`min * N`; resume it with `"resume": token`. A resumed listener that needs no
snapshot gets `sync`.
Besides those, `authenticated` (`{uid, expiresAt}`), `error` (`{target, status,
error}`, for one target or the connection; the connection stays open) and
`closed` (a target the gateway ended).

If the token expires and no fresh one arrived, the gateway closes the connection
(also for a token sent in the `Authorization` header when it connected)
with code 4001. A gateway that is stopping, as in a deploy, closes it with 1001:
connect again and resume. Anything other than JSON text closes it with 4002. A user who is
disabled, deleted or signed out everywhere while connected is closed with 4003, and a change to their
roles re-authorizes their listeners as a fresh token would (see
[Live roles](auth-api.md#live-roles-and-disabled-users)). Tokens are
verified against the Auth API's JWKS, like bearer tokens on requests. Any page
origin may connect unless `-ws-origins` lists the allowed ones: credentials are
never cookies, so another origin gains nothing it could not do with its own
token.

## Pages at another address

For listeners over `GET /v1/listen`, a browser asks the gateway whether a page at another
address may read the stream. Name your pages' addresses with
`-cors-origins=https://app.example.com,http://localhost:5173`, on `flyerbase-data` too if it
serves the listeners (`-realtime`). The rules for an address are those of the
[Data API](data-api.md#pages-at-another-address).

WebSockets don't follow this flag: they keep their own `-ws-origins`.

## How a change is decided

The gateway follows the database's commit log from the snapshot's `readAt`, with
a JetStream ordered consumer filtered to the collection's subjects (or the one
document's subject). It keeps each listener's view: the documents in it, in
query order, with their versions. A version of a document is **in view** when it
matches the query and the rules allow the caller to `list` it (`get` for a
document listener). For each event the gateway updates the view and sends the
difference: `added` for a document that entered it, `modified` for one that
changed in it, `removed` for one that left. Changes caused by one event arrive
as one set, with removals first. The events of a batch count as one: the gateway
holds them until the last is there, and sends the difference after all of them.

The query is matched in memory by `query.Match`, and ordered by `query.Compare`,
both with the same semantics as the SQL the Data API runs; tests check that they
agree with Postgres. When a document is ordered by an array or object value,
which only the database orders, the gateway reads the view again from the
projection instead.

**Limit windows.** A query listener holds the query's `limit` (100 by default).
One for every match (`documents=all` without a `limit`) has no window to keep:
each event changes only its own document.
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

**Shared collections.** With `-shares` (the same file as the Data API's,
[ADR-0019](adr/0019-cross-project-sharing.md)), callers from another project
environment can listen to documents in a shared top-level collection, or
query that collection. Any other target, including collection groups, is
refused with 403 when the listener opens. On every heartbeat the gateway
checks again that a share still admits the caller. Once a share is removed
or expires, the listener ends with an `error` event of status 403 within one
heartbeat, after the gateway reloads the file (`-shares-interval`).

## Scaling

Each gateway replica reads the database's log once: one JetStream ordered
consumer keeps the most recent document events in memory (`-buffer`, 10,000 by
default), and every listener reads from that buffer. A listener whose start lies
further back than the buffer, such as a resume from long ago, gets a consumer of
its own until it catches up. One consumer per listener was the first design; the
load test hit the JetStream consumer limit at about 1,000 listeners.

`TestLoad` in `internal/realtime` measures fan-out: every listener on the same
query, so each write reaches all of them. On a 4-core cloud container, with the
gateway, NATS, Postgres and the test clients on the same machine, a committed
write reached:

| Listeners | p50 | p99 | Heap per listener |
|---:|---:|---:|---:|
| 1,000 | 16 ms | 26 ms | about 8 KB |
| 5,000 | 70 ms | 175 ms | about 8 KB |

Run it with `FLYERBASE_REALTIME_LOAD=<listeners> go test -run TestLoad -v
./internal/realtime`. Each delivered change costs one rules decision for that
listener's caller, which dominates at this scale.

### Sharded databases

With `-shards N` (ADR-0013, [scaling](scaling.md)) a document listener reads
only its document's shard, through one buffer per shard stream on each
replica. Its `readAt`, `position` and event ids are that shard's API
versions, `seq * N + shard`: the same numbers as the document's `version`,
and they resume it as usual. A resume token of another shard is a 400.

A query listener reads every shard, so it keeps one position per shard: the
stream sequence of each shard it has seen. Its event ids are those sequences
joined by dots, such as `12.0.7.30` for four shards, and that string resumes
it. A snapshot and a `sync` event carry the same list as `positions`, and
`readAt` and `position` stay one number, `min(positions) * N`, which every
shard has passed; clients that know only numbers keep working, and the web
SDK turns dotted ids into that number. On resume the gateway sends a new
snapshot only if a shard has a change on the listener's collection between
the token and now. Over the WebSocket (`/v1/connect`) the same position is
each message's `token`, and `listen` takes it back as `resume`.

## Deploying

The [`flyerbase-env` chart](../deploy/charts/flyerbase-env/README.md) runs the
gateway as `flyerbase-realtime` (`realtime.*` values): a stateless Deployment,
optionally with a HorizontalPodAutoscaler on CPU and memory, since memory tracks
open listeners. The edge route (`deploy/gateway/env`) sends `/v1/listen` and
`/v1/connect` to it with no request timeout; idle streams stay open because of
the 15 s `sync` heartbeat. Scaling down closes listeners, which reconnect to
another replica and resume, so the autoscaler scales down slowly.

For small installs, `realtime.embedded: true` serves the listeners from the
`flyerbase-data` pods instead (`flyerbase-data -realtime`, which takes this
gateway's flags) and points the `flyerbase-realtime` Service at them, so the
edge route and the [Firestore endpoint](firestore-api.md) need no change. The
[minimal profile](install-minimal.md) does this. Listeners then share the data
pods' memory and scaling: keep the separate Deployment where listeners need to
scale on their own.

## Limits of this version

- SSE listeners check the token when they open and end when it expires; a
  token revoked before then keeps the stream open until it expires or
  `-max-duration` passes, unless the user is disabled. Use the WebSocket for
  in-band refresh.
- A ruleset change is noticed at the next event that the listener's subjects
  carry, not at the moment of release.
- The view lives in the gateway replica that serves the listener; a reconnect to
  another replica rebuilds it from the projection.
- The web SDK's offline cache comes next (#105).
