# Go SDK

`github.com/ns-consult/flyerbase/sdk/go/flyerbase` is the Go client for the
[Data API](data-api.md), for servers, functions, agent tools and scripts. It
uses only the standard library, and nothing from the rest of the repository.
Queries, transactions and listeners are still to come (#391).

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
