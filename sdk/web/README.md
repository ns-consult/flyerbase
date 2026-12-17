# @flyerbase/web

The browser client for a Flyerbase database: documents, queries, batches,
transactions and realtime listeners. It talks to the
[Data API](../../docs/data-api.md) and the
[realtime gateway](../../docs/realtime.md) over HTTP, with no runtime
dependencies.

```ts
import { Flyerbase } from "@flyerbase/web";

const db = new Flyerbase({
  url: "https://api.example.com",
  token: () => auth.currentToken(), // called before each request
});

const ref = db.collection("posts").doc();
const { version } = await ref.create({ owner: "alice", title: "Hello" });
const snap = await ref.get({ minVersion: version }); // read your own write

const page = await db
  .collection("posts")
  .where("owner", "==", "alice")
  .orderBy("title")
  .limit(20)
  .get();

await db.runTransaction(async (tx) => {
  const s = await tx.get(ref);
  tx.update(ref, { likes: Number(s.get("likes") ?? 0) + 1 });
});

const stop = db
  .collection("posts")
  .where("published", "==", true)
  .orderBy("title")
  .limit(10)
  .onSnapshot((s) => render(s.docs), (err) => console.error(err));
```

## What it does

| Call | Data API |
|---|---|
| `doc(p).get({minVersion})` | `GET /v1/documents/{p}`; a missing document is a snapshot with `exists` false. |
| `create`, `set`, `update`, `delete` | `POST`, `PUT`, `PATCH ?updateMask=`, `DELETE`; `{ifVersion}` sends `If-Match`. |
| `query.get()` | `POST /v1/query`; `nextCursor` and `startAfter` page through results. |
| `batch().commit()` | `POST /v1/batch`: all writes or none. |
| `runTransaction(fn)` | Reads record their versions; `POST /v1/transactions/commit`; `fn` runs again on 409 (5 attempts). |
| `onSnapshot` | `GET /v1/listen` over server-sent events, read with `fetch` so the token goes in the `Authorization` header. |

Listeners reconnect on their own with the last event id, so a dropped
connection costs no new snapshot when nothing changed. A query listener
receives the gateway's limit window: each callback has the ordered `docs` and
the `changes` of one log event. A listener that the gateway refuses (403, 400)
reports the error and stops.

Errors are `FlyerbaseError` with the HTTP `status`; `conflict` is true for 409.

## Not yet

An IndexedDB cache with offline reads, a queue of pending writes and latency
compensation are the next step (#105). Until then every read goes to the
server.

## Development

```sh
npm ci
npm test   # unit tests; integration tests run with FLYERBASE_TEST_PG set
```

The integration tests start `flyerbase-emulator`
([`cmd/flyerbase-emulator`](../../cmd/flyerbase-emulator)): embedded NATS, the
projection, the rules engine, the Data API and the realtime gateway in one
process, with unsigned tokens accepted. Set `FLYERBASE_EMULATOR` to a built
binary, or the tests use `go run`. It needs a Postgres; each run gets a fresh
schema.
