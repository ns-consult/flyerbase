# Consistency across aggregates

An aggregate is a set of data that changes as a unit. In Flyerbase that is
usually a document with its subcollections: an account with its transfers, an
order with its lines. This guide is for the moment when one change touches two of
them, or when you read one right after you wrote the other.

- **In one database with one shard**, which is the default, you can have strict
  consistency across any documents: write them in one commit, and read with a
  version or with `consistency=strong`.
- **Across shards or across projects** there is no shared commit. Use a
  [saga](#when-one-commit-cant-hold-it-a-saga): every step commits on its own, and
  the last one either finishes the work or undoes it.

The examples move money between `accounts/a` and `accounts/b`. The main steps run as tests in
[`consistency_guide_test.go`](../sdk/go/flyerbase/consistency_guide_test.go).
What Flyerbase promises while servers fail is in
[Consistency under failures](consistency.md).

## Why a read can be behind

A write is done once it is in the commit log. Reads and queries come from the
projection in Postgres, which follows the log, usually within milliseconds. So a
plain read right after a write can still give the old document, or a 404 for a new
one. You choose per read how fresh it has to be:

| You need | Do this | What it costs |
|---|---|---|
| Something recent | A plain read | Nothing |
| Your own write | `minVersion` with the version that the write returned | Waits for that version |
| Everybody's writes up to now | `consistency=strong` | One more question to the log, and the wait |
| To decide, and write | Reads and writes in one transaction | Runs again if a document moved |
| To decide, without writing | A transaction with `check` | One question to the log per document |

With one shard, a version is a position in the log of the whole database, not a
count per document. That is what makes the second row work across aggregates.

## Write together

Put every document that has to change together into one
[batch or transaction](data-api.md#batches-and-transactions). It commits whole or
not at all, and no read of the projection sees half of it. Use a transaction when
the new values depend on what is there:

```go
res, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
    from, err := tx.Get(ctx, db.Doc("accounts/a"))
    if err != nil {
        return err
    }
    to, err := tx.Get(ctx, db.Doc("accounts/b"))
    if err != nil {
        return err
    }
    has, _ := from.Data["balance"].(float64) // 0 if there is no such account
    there, _ := to.Data["balance"].(float64)
    if has < 30 {
        return errors.New("not enough money")
    }
    tx.Update(db.Doc("accounts/a"), flyerbase.Data{"balance": has - 30})
    tx.Update(db.Doc("accounts/b"), flyerbase.Data{"balance": there + 30})
    return nil
})
```

The commit fails if any document that you read with `tx.Get` has changed since, also
one that you only read. The SDK then runs the function again, five times at most, so it
must have no other side effects. A commit takes up to 500 writes and 500 reads.

## Read your own write

Every write returns a version. Take the highest one of a commit and pass it on: the
read waits until the projection is there, whichever document or collection you ask for.

```go
var latest int64
for _, w := range res.Writes {
    latest = max(latest, w.Version)
}
b, err := db.Doc("accounts/b").Get(ctx, flyerbase.MinVersion(latest))
page, err := db.Collection("accounts").
    Where(flyerbase.Where("balance", ">=", 30)).MinVersion(latest).Get(ctx)
```

- The answer is at least that new. If the projection doesn't get there in 2 seconds,
  it is a 503, never older data. Ask again.
- If another service or a browser does the reading, send it the version along with the
  id, for example in your API's answer.
- In a database with several shards, a version counts only for the shard of its document. To
  go on from a query, pass its `positions` as `minPositions` ([Queries](data-api.md#queries)).
- The web SDK takes `{ minVersion }` in `get()`. Its `batch().commit()` returns the
  versions, but `runTransaction` returns only what your function returns. After one, use
  a strong read.
- `minVersion` on its own doesn't make a search current. The
  [vector index](data-api.md#search) can be a moment behind the documents.

## Read what everybody wrote

If you don't have a version, for example because someone else wrote, ask for a strong
read. It contains every write that was committed before the read began:

```go
a, err := db.Doc("accounts/a").Get(ctx, flyerbase.Strong())
page, err := db.Collection("accounts").Strong().Get(ctx)
```

```ts
const a = await db.doc("accounts/a").get({ consistency: "strong" });
const page = await db.collection("accounts").get({ consistency: "strong" });
```

```sh
curl "$URL/v1/documents/accounts/a?consistency=strong" -H "Authorization: Bearer $TOKEN"
curl "$URL/v1/query" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"collection": "accounts", "consistency": "strong"}'
```

[Aggregations](data-api.md#aggregations) and [listeners](realtime.md#protocol) take it
too, in both SDKs as well. In the web SDK a strong read never answers from the offline cache: it
fails if the server can't be reached.

**Two reads aren't one moment.** Between a read of `accounts/a` and one of `accounts/b`,
a transfer can commit, and you see the money twice or not at all. That is also so with
strong reads. Either get both in one query, which is a snapshot of one moment, or check
them as below. Two listeners aren't in step with each other either, while one listener on
a query shows a commit's changes to that query together.

## Decide from several aggregates

If you write, a transaction does it. If you only read, before you ship a parcel for
example, call `Check` (`check()` in the web SDK) at the end. It asks the log whether every
document is still as you read it, so all of them were true at the same moment:

```go
_, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
    order, err := tx.Get(ctx, db.Doc("orders/o1"))
    if err != nil {
        return err
    }
    payment, err := tx.Get(ctx, db.Doc("payments/o1"))
    if err != nil {
        return err
    }
    ready = order.Data["state"] == "packed" && payment.Data["state"] == "paid"
    return tx.Check(ctx)
})
```

If a document has moved, `RunTransaction` runs the function again, as it does for a commit. So
return the error that `Check` gives you.

Something can change right after the check. If that matters, write the decision down in
the same transaction, such as `state: "shipping"` on the order, instead of only checking.

### A decision from a query

A transaction checks the documents that it read by path. A **new** document that
your query would have found isn't among them. Two transactions that both see "no open
transfer" could both open one. So the commit has to check the query as well.

- **With a Firebase SDK or an Admin SDK** on the
  [Firestore endpoint](firestore-api.md), a query, a count or a sum that you read in
  a transaction is checked at its commit, and the SDK runs your function again if a write
  has changed the result.
- **Over the Data API**, send the query with its `readAt` in `queries` of
  `/v1/transactions/commit` ([Batches and transactions](data-api.md#batches-and-transactions)).
- **Flyerbase's own Go and web SDKs** don't send queries yet.

With those, or where the transaction writes below another top-level document than it
queries on a [sharded database](scaling.md), give the set a guard: one document that every
writer of the set changes in the same commit, and that every decision reads first.

```go
account, err := tx.Get(ctx, db.Doc("accounts/a")) // the guard
if err != nil {
    return err
}
open, err := db.Collection("accounts/a/transfers").
    Where(flyerbase.Where("state", "==", "open")).
    MinVersion(account.Version).Get(ctx)
if err != nil {
    return err
}
if len(open.Documents) > 0 {
    return errors.New("one is open")
}
tx.Create(db.Doc("accounts/a/transfers/t1"), flyerbase.Data{"state": "open"})
tx.Update(db.Doc("accounts/a"), nil, flyerbase.With(flyerbase.Increment("transfersChanged", 1)))
```

`MinVersion` belongs to it: without it, the query could be older than the guard. A writer
that leaves the guard out isn't noticed, so let one service make these writes.
If the rule is "only one with this name", you need no query: make the name the document's
id and use `Create`, which fails if it is there.

## In a function

A [function](functions.md) can run before the projection has the write that triggered it.
Read with `consistency=strong`. On a database with one shard, the event's `ce-sequence` as
`minVersion` does it too. With several shards it doesn't, because `ce-sequence` is then the
position in one shard and not the API's version.

## When one commit can't hold it: a saga

You need one if the aggregates are

- in different shards. A commit across them is a 400. First see whether the data can live
  under one top-level document, or the database on [one shard](scaling.md);
- in different projects, or in a system that isn't Flyerbase, such as a payment provider.

A saga is a row of commits. Between them, others see the work half done, so give that a
name in your data, such as `state: "sending"`. Here `accounts/a` pays 10 to `accounts/b` on
another shard:

```text
1. on a, one commit:   balance -10, and the transfer t1 "sending"
2. on b, one commit:   balance +10, and the receipt t1 "accepted"     (or only "not accepted")
3. on a, one commit:   the transfer t1 "done"                         (or "returned", balance +10)
```

**Step 1** is the request. The work to be done is written down in the same commit as the
first change, so neither exists without the other. The commit log takes the place of the
outbox table that you may know from other databases.

```json
{"writes": [
  {"op": "update", "path": "accounts/a", "transforms": [{"field": "balance", "op": "increment", "value": -10}]},
  {"op": "create", "path": "accounts/a/transfers/t1", "data": {"to": "b", "amount": 10, "state": "sending"}}]}
```

This goes to `POST /v1/batch`. To refuse a transfer when the money isn't there, read the
account in a transaction as above. The caller chooses the id `t1`, so that sending the
request twice is a 409 and not a second transfer.

**Steps 2 and 3** are a function on `accounts/{account}/transfers/{id}` with
`events: [created]`. It reads the transfer with `consistency=strong`, and stops if it is no
longer `sending`. Then it asks the other side:

```json
{"writes": [
  {"op": "create", "path": "accounts/b/received/t1", "data": {"accepted": true}},
  {"op": "update", "path": "accounts/b", "transforms": [{"field": "balance", "op": "increment", "value": 10}]}]}
```

| Answer | What the function does |
|---|---|
| 200 | It is accepted |
| 404, there is no `accounts/b` | Creates only the receipt, with `"accepted": false` |
| 409, for either of these | An earlier delivery has decided already |
| 503, 504 or none | Fails, so that the event is delivered again |

After any of the first three, it reads the receipt with `consistency=strong` and goes by what
**that** says. Then it finishes, with the version of the transfer that it read at the start. For
`accepted: false`:

```json
{"writes": [
  {"op": "update", "path": "accounts/a/transfers/t1", "ifVersion": 41, "data": {"state": "returned"}},
  {"op": "update", "path": "accounts/a", "transforms": [{"field": "balance", "op": "increment", "value": 10}]}]}
```

For `accepted: true` it only sets the state to `done`. A 409 here means that another delivery
has finished it, which is fine.

### What makes it safe

- **Every step can come twice.** Functions are delivered at least once. The receipt is in the
  same commit as the money, so a second try can't pay again. An
  [idempotency key](data-api.md#repeating-a-write-safely) isn't enough here: it holds for two
  minutes, and an event can be delivered again much later.
- **The other side decides once, and writes down a no as well.** Without that, one delivery could
  find no account and return the money while the next finds the account, just opened, and pays it.
- **Only one outcome.** `ifVersion` lets a single delivery finish the transfer.
- **Undoing is a new change.** The money goes back with an `increment`, not by writing the old
  balance, which others may have changed since.
- **The chain stays together.** Send the event's [causality headers](data-api.md#causality) with
  each batch. The templates' `db` has only single writes, so a batch is a request of your own:
  add the headers yourself, and skip it in a [dry run](functions.md#dry-run).

### When it gets stuck

After five attempts an event goes to the [dead letters](functions.md#dead-letters), and the
transfer stays `sending`. `flyerbase functions failed` shows it, and `resend` tries again. To
notice it by yourself, run a [scheduled function](functions.md#schedules) that queries for
transfers that have been `sending` for too long. It may run the same steps again, because they
can come twice. It must not just return the money: the other side may have accepted.

### Across projects

The steps are the same, but nobody writes into another project's database: a
[share](sharing.md) is read-only. The other project offers an HTTPS endpoint of its own for step
2, checks who calls, and commits the receipt and the change on its side. Send the transfer's id
with the call and get the decision back. With a payment provider, that id is the idempotency key
that you give them. If they keep keys only for a while, ask them for the payment's state before
you try again after that.

## Where strict consistency ends

- **Several shards.** A commit across top-level documents is a 400
  ([#1174](https://github.com/ns-consult/flyerbase/issues/1174)). `minVersion` waits only for the
  shard of the document that the version came from. `consistency=strong` on a query waits for all of
  them, and `check` works across them. A query's `readAt` is no `minVersion` there: use its
  `positions`.
- **Rules that look at another document** see it as it was committed last, so a role that
  you take away is gone for the next request ([Entities](rules.md#entities)). But the look
  and the write are two steps: if the other document changes between them, the write still
  goes through. If something must always hold between two documents, let one service make
  those writes and check it in a transaction. With [imported Firestore rules](rules-firestore.md),
  `getAfter()` and `existsAfter()` also see the documents that the same commit writes.
- **A stream leader that is cut off** from the other servers can answer strong reads, checks and the
  rules' lookups with old data for some seconds. It can't commit writes, so a transaction that writes is safe
  ([Limits](consistency.md#limits)).
