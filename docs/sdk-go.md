# Go SDK

`github.com/ns-consult/flyerbase/sdk/go/flyerbase` is the Go client for the
[Data API](data-api.md), for servers, functions, agent tools and scripts. It
uses only the standard library, and nothing from the rest of the repository.
It covers documents, queries, batches, transactions, listeners, search, storage, push messages, task queues and topics.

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
`StaticToken` sends one token; `RefreshToken(authURL, refresh, OnRefreshToken(save))`
exchanges a refresh token at the Auth API's `/v1/token` endpoint on first use,
caches the access token, refreshes it proactively before expiry, and notifies
`save` whenever the refresh token rotates. For a workload, return a fresh token
from the Auth API's token exchange ([auth](auth-api.md)) and cache it until it
expires.

## Documents

| Call | Request | Notes |
|---|---|---|
| `Get(ctx, MinVersion(v)?, Strong()?)` | `GET /v1/documents/{path}` | A missing document is not an error: `Exists` is false. `MinVersion` waits until the projection has your write, `Strong` until it has everybody's. |
| `Create(ctx, data, opts...)` | `POST` | `ErrConflict` if it exists. |
| `Set(ctx, data, opts...)` | `PUT` | Writes the whole document. |
| `Update(ctx, fields, opts...)` | `PATCH ?updateMask=` | Dotted field paths change nested fields. The document must exist. |
| `Delete(ctx, opts...)` | `DELETE` | |

`IfVersion(v)` makes the write fail with `ErrConflict` unless the document
is at version `v` (0: it must not exist). Every document write, batch commit
and transaction commit sends an `Idempotency-Key` (a random key by default, or
a caller-supplied key via `IdempotencyKey(key)` on document writes) and retries
up to twice within 90 seconds if the connection breaks or the server returns
504 with `{"outcome":"unknown"}`; if the outcome stays unknown, the error
matches `ErrUnknownOutcome`. `Snapshot.DataTo(&v)` decodes the
fields into a struct.

### Times, bytes, places and references

JSON has no such values, so a document names them beside its fields
([value types](data-api.md#batches-and-transactions)). The SDK does that for you, in both directions:

| Value in Go | Type in the document |
|---|---|
| `time.Time` | `timestamp`, in UTC and to the microsecond |
| `[]byte` | `bytes` |
| `GeoPoint{Latitude, Longitude}` | `geopoint` |
| `DocumentRef`, from `db.Doc(path)` | `reference` |
| `float64` that is NaN or infinite | `double` |

They may stand in maps and lists, in filters and in `ArrayUnion`. What you read
comes back as these types, so a document that is read, changed and written
whole stays what it was, also for the web SDK and Firebase's:

```go
s, err := db.Doc("posts/p1").Get(ctx)
if err != nil {
    return err
}
created, _ := s.Data["createdAt"].(time.Time)
s.Data["dueAt"] = created.Add(24 * time.Hour)
_, err = db.Doc("posts/p1").Set(ctx, s.Data, flyerbase.IfVersion(s.Version))
```

With `DataTo`, a time goes into a `time.Time` field, bytes into a `[]byte` and a
reference into a `string`, its path. The fields of a struct inside `Data` are
sent as plain JSON, so a time in one is stored as a text.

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
returns a changed copy. `All` reads each page at least as of the page before
it, so a later page is never older. `Strong()` makes a query, an `Aggregate` or
a `Listen` of it see every write committed before it. On a database with
several shards, a `Page` has `Positions`, for `MinPositions` of a later query. `Page.OmittedRules` lists permit rules the
server could not turn into a filter (documents only they allow are left
out).

To count the documents of a query, or to add up a field of theirs or take its
average, without reading them:

```go
r, err := db.Collection("cities").
    Where(flyerbase.Where("state", "==", "CA")).
    Aggregate(ctx, flyerbase.Count("cities"), flyerbase.Sum("people", "pop"), flyerbase.Average("mean", "pop"))
if err != nil {
    return err
}
fmt.Println(r.Values["cities"], r.Values["people"], r.Values["mean"]) // 2 4770000 2.385e+06
```

`Aggregate` sends one request with up to five aggregations, each with a name of
its own ([Data API](data-api.md#aggregations)). `Values` has each result by that
name:

| Made with | Type of the result |
|---|---|
| `Count(name)` | `int64` |
| `Sum(name, field)` | `int64`, `*big.Int` if a whole number is too large for that, or `float64`; 0 if no document has a number there |
| `Average(name, field)` | `float64`, or `nil` if no document has a number there |

- A sum and an average can also be NaN or infinite.
- Without a `Limit` every document of the query counts, and here a limit may be
  over 1000.
- Beside a sum or an average, a count counts only the documents that have the
  field, as the API does. To count them all, ask for the count by itself.
- `ReadAt` is the log sequence that the numbers are consistent with: with
  `MinVersion(r.ReadAt)` a later query sees at least the same writes.
  `OmittedRules` lists, as in a `Page`, permit rules that the server could not
  turn into a filter: documents only they allow don't count.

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
backoff. `tx.Get` is a strong read: it sees every write committed before it.
The retry reads each conflicting document at least at the version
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

To see what is in a folder, all at once or a page at a time:

```go
all, err := db.Bucket("uploads").ListAll(ctx, "users/"+uid)
if err != nil {
    return err
}
for _, f := range all.Files {
    fmt.Println(f.Name, f.Size, f.ContentType) // users/alice/cv.pdf 90112 application/pdf
}
fmt.Println(all.Folders) // [users/alice/flyers]

page, err := db.Bucket("uploads").List(ctx, "users/"+uid, flyerbase.ListOptions{
    PageSize:  50,
    PageToken: token, // empty for the first page
})
if err != nil {
    return err
}
token = page.NextPageToken // empty after the last page
```

The names are full ones, and the empty folder is the bucket itself. Both calls
return only what the caller may read. A folder that is empty or isn't there is an
empty `Listing` and no error. `List` sends one request; `PageSize` is 1 to 1000, or 0
for the API's own size. A page can be short or even empty and still not be the
last one, so go on until `NextPageToken` is empty. It can be kept, and another
program can go on from it. `ListAll` asks for page after page, and
if one of them can't be read it returns the error and no files. See
[Listing a folder](storage.md#listing-a-folder).

## Push messages

```go
id, err := db.SendMessage(ctx, flyerbase.Message{
    Topic:    "jazz",
    Title:    "Jazz night",
    Body:     "Friday 8 pm",
    Data:     map[string]string{"flyer": "events/abc"},
    Priority: "high",
    TTL:      time.Hour,
})
status, err := db.WaitForMessage(ctx, id)
for _, r := range status.Receipts {
    fmt.Println(r.Device, r.Delivered, r.Error)
}
```

Exactly one of `User` (a uid), `Topic` and `Device` (a device's id) picks who
gets the message. Without one, or with more than one, `SendMessage` returns an
error and sends nothing. `Data`, `Priority` (`"high"` or `"normal"`) and `TTL`,
how long the message is worth delivering, are optional. The API takes whole
seconds, so a `TTL` is rounded up to the next one; the longest is 28 days.

A message can also have a picture, and replace an older one:

```go
id, err := db.SendMessage(ctx, flyerbase.Message{
    Topic:       "match-12",
    Title:       "2:1",
    Body:        "Goal in the 78th minute",
    Image:       "https://cdn.example.com/goals/78.png",
    CollapseKey: "score-match-12",
})
```

- `Image` is the full `https` address of a picture that the devices can load. The
  message needs a `Title` or a `Body` beside it.
- `CollapseKey` names what the message is about, in at most 64 bytes. If a newer
  message with the same key comes while an older one still waits for a device that
  is offline, the device gets only the newer one.

`SendMessage` refuses any other address, a picture alone and a longer key, and
sends nothing then. What the devices do with the two:

| Device | `Image` | `CollapseKey` |
|---|---|---|
| Android | shows the picture in the notification | the newer message replaces one that still waits; one that is shown already stays |
| Apple's devices | show the picture only if the app has a notification service extension that loads it from the `image` in the payload | the newer message replaces one that still waits, and one that is shown already |
| Browsers | your service worker gets it as `notification.image` and passes it to `showNotification`; not every browser shows it | the newer message replaces one that still waits; one that is shown already stays, unless your service worker gives both the same `tag` |

A `Link` opens a page when somebody taps the message:

```go
id, err := db.SendMessage(ctx, flyerbase.Message{
    User:  "alice",
    Title: "Jazz night",
    Body:  "Friday 8 pm",
    Link:  "https://example.com/events/abc",
})
```

- `Link` is a full `https` address of at most 2,048 bytes. The message needs a
  `Title` or a `Body` beside it, and no `link` of its own in `Data`.
  `SendMessage` refuses anything else and sends nothing.
- Browsers that get the message through FCM open the page by themselves. In your
  app and with Web Push,
  [a few lines of code](messaging.md#open-a-page-on-a-tap) open it.

[How each push service gets them](messaging.md#web-push) is in the Messaging API's
page.

`SendMessage` returns once the [Messaging API](messaging.md) has accepted the
message, and the devices get it after that. `WaitForMessage` returns once the
API is through with every device, and `MessageStatus` returns at once with how
far it is:

- `Receipts` has a receipt for each device that the API is through with:
  `Delivered`, or the `Error` that says why the device didn't get it.
  `MessageReceipts` returns these alone.
- `Finished` says that no more receipts come, and `Devices` then how many
  devices have one. A message that nobody gets is finished with 0.
- `Known` is false if the API can't say whether the message is finished: for an
  id that no message has, or a message from before the API kept track.

`WaitForMessage` asks again until then, every 2 seconds at most. Give it a
context with a deadline. When that ends, it returns the last status that it saw
with the context's error. If the API refuses, or `Known` is false, it returns
an error at once.

To look without waiting:

```go
receipts, err := db.MessageReceipts(ctx, id) // so far
status, err := db.MessageStatus(ctx, id)     // and whether more may come
```

A message to a `Topic` goes to the devices in it. Your program says which those are:

```go
device, err := db.RegisterDevice(ctx, "fcm", token) // the token that the app got
if err != nil {
    log.Fatal(err)
}
err = db.Subscribe(ctx, "match-12", device)
err = db.Unsubscribe(ctx, "match-12", device)
err = db.UnregisterDevice(ctx, device) // no message reaches it any more
```

- `RegisterDevice` makes a device known and returns its id. The provider is `"fcm"`,
  `"apns"` or `"webpush"`, and the token is what that push service gave to the app; for a browser it is
  the JSON of its push subscription. Doing it again gives the same id.
- `Subscribe` and `Unsubscribe` put a device in a topic and take it out. Doing it twice is
  no error. A topic has 1 to 128 letters, digits, `_` and `-`.
- `UnregisterDevice` forgets a device. If it isn't known, the error is `ErrNotFound`.

Whoever has a device's token can send to the device, so no error has it in it. Don't log
it either.

All these calls go to `/v1/messaging/` at the client's URL, which the edge gateway
routes to the Messaging API. The rules decide with the actions `send` and
`readReceipts`. What the API refuses, such as a title, text and data of more
than 4 KiB together, is an [`*Error`](#errors).

## Task queues

```go
task, err := db.Enqueue(ctx, "thumbnails", flyerbase.Task{
    ID:    "photo-42",
    Data:  map[string]any{"photo": "photos/42.jpg"},
    Delay: time.Hour,
})
if err != nil {
    return err
}
fmt.Println(task.ID, task.At, task.Duplicate)
```

`Enqueue` puts a task into a [task queue](functions.md#task-queues), and the
queue's function gets it once it is due.

- `Data` is what the function gets, written as `encoding/json` does. It is the only
  field that a task needs. A `json.RawMessage` or a `json.Number` keeps all its digits.
- `At` is a time at which the task is due, and `Delay` is how long it waits. A task
  has one of them or neither, and waits at most 30 days. Without them, or with an
  `At` that has passed, it is due at once. The answer's `At` says when a task that
  waits is due.
- `ID` names the task. The queue doesn't take a second task with the same `ID` while
  the first is waiting, planned or in progress, and for 10 minutes after it finished.
  The answer's `Duplicate` is true then, and the task isn't added. `Pending` says whether
  the first one is still there, and `At` when it was planned for. Without an `ID` the API
  makes one up, which is in the answer.

`Enqueue` sends the task once and never again by itself. If the answer gets lost, the
task may be in the queue or not. A task with an `ID` can safely be enqueued again
until 10 minutes after it finished; one without may then run twice.

A task without `Data`, with both `At` and `Delay`, or one that waits less than nothing
or more than 30 days is refused before anything is sent. The rules decide with the
action `enqueue` on the queue ([rules](rules.md#task-queues)). What they or the API
refuse is an [`*Error`](#errors).

## Topics

```go
id, err := db.Publish(ctx, "user-signed-up", flyerbase.TopicMessage{
    Data:       map[string]any{"uid": "alice"},
    Attributes: map[string]string{"plan": "free"},
})
```

`Publish` sends a message to every Function that subscribes to a [topic](functions.md#topics), and returns its id once
it is stored. The payload is `Data`, written as `encoding/json` does, or `Bytes`. `Attributes` alone will do. The message
is sent once and never again by itself: a program that publishes again after a lost answer may have published twice.
The rules decide with the action `publish` on the topic ([rules](rules.md#topics)).

## Flags

```go
flags, err := db.Flags(ctx, flyerbase.FlagContext{"plan": "pro"})
if err != nil {
    log.Printf("flags: %v", err) // flags has none then, and the program goes on
}
if flags.Bool("new-checkout", false) {
    // ...
}
```

`Flags` asks the [Config API](config.md#serving-flags) once for all flags of whoever the
client's token is for. `db.Flag(ctx, "new-checkout", about)` asks for one flag and gives the
same type of value, which knows of no other flag. The `FlagContext` is what your program
adds for the targeting. The server takes who somebody is from the token, whatever the
context says.

- `Bool`, `String`, `Int` and `Float` read a flag, and `JSON` one that is an object or a
  list. The second argument is what counts if the flag isn't there, is switched off, has an
  error or is of another kind. Nothing is converted: the text `"12"` is no `Int`.
- `Int` keeps all digits of a whole number, also above 2^53, and takes `12.0` as 12. A
  number with a fraction, or one that doesn't fit an `int64`, is only a `Float`.
- `Why` says how a flag came to its value, for a log: the server's variant and reason, the
  flag's error, `FLAG_NOT_FOUND`, or why the request failed.
- The value stays as it is, and any number of goroutines can read it. Ask again to see
  what has changed.

If the request fails, there is an error, and the value beside it gives your second argument
each time, so a program can go on without the flag server. What the server refuses is an
[`*Error`](#errors), and a flag that isn't there is `ErrNotFound` for `Flag`.

`WithConfigURL` sets the Config API's address if the Data API's doesn't serve
`/ofrep/` too.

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
