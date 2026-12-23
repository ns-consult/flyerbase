# Go SDK

`github.com/ns-consult/flyerbase/sdk/go/flyerbase` is the Go client for the
[Data API](data-api.md), for servers, functions, agent tools and scripts. It
uses only the standard library, and nothing from the rest of the repository.
Listeners, storage and search are still to come (#391).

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
and lose again. Any other error from `fn` ends the transaction with nothing
written.

A transaction that only reads commits nothing. To act on a decision made
from reads alone, call `tx.Check(ctx)`: it asks the log whether every read
is still current, and returning its conflict from `fn` runs `fn` again.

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
the build.
