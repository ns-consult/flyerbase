# Go SDK

`github.com/ns-consult/flyerbase/sdk/go/flyerbase` is the Go client for the
[Data API](data-api.md), for servers, functions, agent tools and scripts. It
uses only the standard library, and nothing from the rest of the repository.
It covers documents, queries, batches, transactions, listeners, search and storage.

```go
import "github.com/ns-consult/flyerbase/sdk/go/flyerbase"

db := flyerbase.New("https://data.example.com", flyerbase.StaticToken(token))

res, err := db.Doc("posts/p1").Create(ctx, flyerbase.Data{"title": "Hello"})
snap, err := db.Doc("posts/p1").Get(ctx, flyerbase.MinVersion(res.Version))
if snap.Exists {
    fmt.Println(snap.Data["title"], snap.Version)
}
```

## Tokens

`New` takes a `TokenSource`, a function called before every request.
`StaticToken` sends one token; for a workload, return a fresh token from
the Auth API's token exchange ([auth](auth-api.md)) and cache it until it
expires.

## Documents

| Call | Request | Notes |
|---|---|---|
| `Get(ctx, MinVersion(v)?)` | `GET /v1/documents/{path}` | A missing document is not an error: `Exists` is false. `MinVersion` waits until the projection has your write. |
| `Create(ctx, data)` | `POST` | `ErrConflict` if it exists. |
| `Set(ctx, data, IfVersion(v)?)` | `PUT` | Writes the whole document. |
| `Update(ctx, fields, IfVersion(v)?)` | `PATCH ?updateMask=` | Dotted field paths change nested fields. The document must exist. |
| `Delete(ctx, IfVersion(v)?)` | `DELETE` | |

`IfVersion(v)` makes the write fail with `ErrConflict` unless the document
is at version `v` (0: it must not exist). `Snapshot.DataTo(&v)` decodes the
fields into a struct.

## Queries

```go
q := db.Collection("posts").
    Where(flyerbase.Where("owner", "==", uid), flyerbase.Where("published", "==", true)).
    OrderBy("createdAt", true).
    Limit(50)
page, err := q.Get(ctx)       // one page; page.NextCursor if there may be more
docs, err := q.All(ctx)       // every page
```

`Or(...)` and `And(...)` combine filters; `db.CollectionGroup("comments")`
queries every collection with that id. A `Query` is a value: each method
returns a changed copy. `All` reads later pages at least at the first page's
`ReadAt`, so the pages agree. `Page.OmittedRules` lists permit rules the
server could not turn into a filter (documents only they allow are left
out).

## Batches

```go
res, err := db.Batch().
    Create(db.Doc("posts/a"), a).
    Update(db.Doc("posts/b"), flyerbase.Data{"title": "new"}, flyerbase.At(v)).
    Merge(db.Doc("counters/posts"), nil, flyerbase.With(flyerbase.Increment("count", 1))).
    Delete(db.Doc("posts/c")).
    Commit(ctx)
```

Up to 500 writes commit together or not at all. `At(v)` is `IfVersion` for
one write; `With` adds transforms (`ServerTimestamp`, `Increment`,
`ArrayUnion`, `ArrayRemove`), applied at commit.

## Transactions

```go
_, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
    s, err := tx.Get(ctx, ref)
    if err != nil {
        return err
    }
    tx.Update(ref, flyerbase.Data{"title": s.Data["title"].(string) + "!"})
    return nil
})
```

Read every document first (`tx.Get`), then add writes as on a batch. The
writes commit only if no document read has changed since; on a conflict
`fn` runs again (5 attempts by default, `MaxAttempts(n)`), with random
backoff. The retry reads each conflicting document at least at the version
the conflict reported, so it does not read a view that has not caught up
and lose again. If the view does not catch up in time, that attempt is over
and `fn` runs again. Any other error from `fn` ends the transaction with
nothing written.

A transaction that only reads commits nothing. To act on a decision made
from reads alone, call `tx.Check(ctx)`: it asks the log whether every read
is still current, and returning its conflict from `fn` runs `fn` again.

## Listeners

```go
l := db.Collection("posts").Where(flyerbase.Where("owner", "==", uid)).Limit(50).Listen(ctx)
defer l.Close()
for {
    v, err := l.Next(ctx)
    if err != nil {
        return err // a refused listener's *Error, ErrListenerClosed, or ctx's error
    }
    for _, c := range v.Changes {
        fmt.Println(c.Type, c.Doc.Path, c.NewIndex)
    }
    // v.Docs is the whole view, in query order.
}
```

`Query.Listen` follows a query's first page and `DocumentRef.Listen` one
document, over the realtime gateway's server-sent events
([realtime](realtime.md)). The first `View` holds the current documents, all
`Added`; each later one holds the changes of one write (all the changes of a
batch or transaction together) and the view after them. The listener
reconnects by itself, with the last event id, so the gateway resumes without
a new snapshot when nothing was missed; when something was, a new snapshot
replaces the view, again with every document `Added`. A refused listener (a query the rules don't allow) ends: `Next`
returns its `*Error`. `WithRealtimeURL` points listeners at a gateway on
another address than the Data API.

## Search

```go
res, err := db.Collection("posts").Search(ctx, "jazz night", flyerbase.SearchLimit(5))
for _, h := range res.Hits {
    fmt.Println(h.Path, h.Distance, h.Data["title"])
}
```

`Search` finds the documents nearest to the text over the collection's
vector index (`POST /v1/search`, [Data API](data-api.md#search)), nearest first, with
their cosine distance. The rules decide which documents come back, as for a
query. The index follows the projection, so a document just written may
take a moment to appear even with `SearchMinVersion`.

## Storage

```go
obj := db.Bucket("uploads").Object("users/" + uid + "/flyer.png")
info, err := obj.Upload(ctx, f, size, "image/png")
url, expires, err := obj.URL(ctx)   // a signed URL, no token needed, 15 minutes
r, err := obj.Download(ctx)         // the content, through that URL
_, err = obj.Delete(ctx)
```

These call the [Storage API](storage.md) at `/v1/buckets/`, which the edge
gateway routes on the same address as the Data API; `WithStorageURL` points
them elsewhere. The rules decide with the object's path, size and content
type, and every upload and delete emits an event on the log
(`ObjectInfo.EventID`, `Sequence`).

## Errors

A refused request is an `*flyerbase.Error` with the status and message. On
a version conflict, `Path` and `Version` say which document moved and where
it is now. `errors.Is` matches `ErrNotFound`, `ErrConflict`,
`ErrPermissionDenied` and `ErrUnauthenticated`.

## Tests

The SDK's tests run against `flyerbase-emulator` with `-check-openapi`, so
every request and answer is checked against
[the OpenAPI document](schemas/openapi/data-api.openapi.json). They need
`FLYERBASE_TEST_PG`; set `FLYERBASE_EMULATOR` to a built emulator to skip
the build. The storage test runs the Storage API in process over SeaweedFS
and needs `FLYERBASE_TEST_S3`.
