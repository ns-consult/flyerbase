# Importing Firestore Security Rules

`flyerbase rules import` translates a `firestore.rules` file into a Flyerbase
ruleset ([rules engine](rules.md)), so an app moving from Firestore keeps its
access rules. Code lives in
[`internal/rules/firestore`](../internal/rules/firestore). Issue #326, epic #327.

```sh
flyerbase rules import -out rules/ firestore.rules
flyerbase rules check rules/
```

The ruleset has three files:

- `schema.cedarschema`: one entity type per `match` path, with the document
  fields the rules read and the types inferred from how they are used.
- `policies.cedar`: one `permit` per `allow` and entity type. Each carries
  the source line and the original statement in a comment.
- `paths.json`: the manifest. It tells the enforcement point which entity
  type a document path is, which wildcards to bind and which documents to
  look up for `get()` and `exists()`.

The command checks the ruleset the same way `flyerbase-rules` does when it
loads one, then prints a report. `-min-coverage 90` fails when fewer than
90% of the `allow` statements translate fully, which is useful in CI.

## Safety: never wider than the rules file

Anything that does not translate becomes `false`, and the report names its
line. Firestore denies on an error, and the translation keeps that: each
comparison is guarded by `has` tests, so a missing field makes that
comparison false, not the whole rule. Negations are pushed down to the
comparisons, so `!(resource.data.x == 1)` is still false when `x` is
missing. An `allow` whose condition is entirely false is dropped.

## How Firestore maps to Cedar

| Firestore | Cedar |
|---|---|
| `match /users/{uid}/posts/{id}` | `resource is Users_Posts` (id `alice/posts/p1`, collection `users`) |
| `match /{document=**}` | the same policy for every entity type it covers, plus a catch-all type |
| `read`, `write`, `get`, `list`, `create`, `update`, `delete` | actions `get`, `list`, `create`, `update`, `delete` |
| `request.auth != null` | `principal is User` |
| `request.auth.uid`, `request.auth.token.x` | `principal.uid`, `principal.token.x` |
| a wildcard such as `uid` | `context.params.uid` |
| `resource.data.x` | `resource.x` |
| `request.resource.data.x` | `resource.__next__.x` |
| `resource.id` | `context.params.__id__` |
| `data.keys().hasOnly([...])` | `[...].containsAll(resource.__next__.__keys__)` |
| `diff(resource.data).affectedKeys()` | `context.updateMask` |
| `get(/databases/$(database)/documents/users/$(uid)).data.role` | `context.lookups.r0.role` |
| `exists(...)` | `context.lookups.r0 in Collection::"users"` |
| `x in list`, `hasAny`, `hasAll`, `hasOnly` | `contains`, `containsAny`, `containsAll` |
| `list.size() == 0`, `> 0` | `isEmpty()` |
| `x is string` | the field is present (the enforcement point drops values of other types) |
| `request.time`, `duration.value(1, 'd')`, `timestamp.date(2030, 1, 1)` | `context.now`, `duration("1d")`, `datetime("2030-01-01")` |
| `s.matches('.*@example[.]com')`, `s.matches('https?://.*')` | `s like "*@example.com"`, `s like "https://*" \|\| s like "http://*"` |
| `request.resource.data.keys() == resource.data.keys()` | equality of the two `__keys__` sets |
| `request.query.limit` | `context.limit` |
| `id[0:2] == 'aa'`, `x[1:]`, `x[:3]` (a range of a path part, a top-level field, `request.auth.uid` or a top-level claim, compared by `==` or `!=`) | `context.values.v0 == "aa"`: the enforcement point cuts the text, in UTF-16 units as Firestore does, and leaves the value out where Firestore fails (the text is too short, or the start is not before its end), so the rule says no |
| `request.resource.data.team == (request.auth != null ? request.auth.token.team : null)`, also in a function, and `c ? null : value` | only the side that `c` picks counts. A top-level field compared with a top-level claim, or with `null`, is compared by the enforcement point's encoding of both (`context.values`), so a missing field or claim is a no for `==` and `!=`, a null one equals `null`, and a claim of any type is no error |
| `id == request.auth.uid + '-' + request.resource.data.code` (a part of the path compared by `==` or `!=` with up to eight texts, `request.auth.uid`, claims, parts of the path and top-level fields of the new document joined by `+`) | `context.params.id == context.values.v0`: the enforcement point joins the texts for each request. A part that is missing or not a text leaves the value out, so the rule says no |
| `getAfter(...).data.order`, `existsAfter(...)` | `context.after.a0.data.order`, `context.after.a0.exists`: the Data API works out every write of the request (a single write, a batch or a transaction, masks and transforms done) before it asks about the first, and reads a document that the request doesn't write as `get` would |
| functions and `let` | inlined at each call |

Names with two leading and trailing underscores are reserved in Firestore,
so `__keys__`, `__next__` and `__id__` never clash with a document field.

Firebase's server SDKs bypass Security Rules, so by default the ruleset
permits Flyerbase workloads everything (`-no-workloads` turns that off). An
agent acting for a user gets that user's access (`-no-delegated-agents`
turns that off); the Data API evaluates the user as well, so this never
widens anything.

## What the enforcement point does

`firestore.Manifest.Request` builds the rules request for a document
operation: the resource entity with the stored document's fields, the
proposed document under `__next__`, `__keys__` for both, the bound
wildcards and the lookup ids. It drops fields whose values don't fit the
schema, so a rule that reads one fails closed, as a type error does in
Firestore. `Manifest.List` does the same for a query on a collection.

To enforce an imported ruleset, mount the same directory into both services:

- `flyerbase-rules -rules DIR -pg URL -entities ...`, with the `-entities`
  value the import prints, so `get()` and `exists()` load documents from the
  projection.
- `flyerbase-data -firestore-ruleset DIR`, which reads `paths.json` and
  replaces `-types`. Every document path, subcollections included, gets the
  type of its match statement; a path no match covers is denied. Queries
  plan with the bound wildcards, so `match /users/{uid}/notes/{n}` with
  `allow list: if request.auth.uid == uid` lists a user's own notes.
  Collection group queries are denied for now.

## Coverage on public rules files

[`testdata/corpus`](../internal/rules/firestore/testdata/corpus) holds 14
rules files copied, with their licenses, from Firebase samples and
codelabs, Excalidraw, FlutterFire, React Native Firebase and ReactFire.
Together they have 56 allow statements, and 54 of them (96%) translate
fully. Every translated ruleset loads under strict validation.
[COVERAGE.md](../internal/rules/firestore/testdata/corpus/COVERAGE.md) has
the table per file and each issue. `TestCorpus` fails when coverage changes,
so a translator change shows its effect in review.

Files without a license that allows copying are measured but not included.
The [next-firebase-course rules](https://github.com/fireship-io/next-firebase-course/blob/5a6baa6c9ca86dc8020abaad78123256f21dafbb/firestore.rules)
translate all 11 allow statements (100%), with `getAfter()` and `existsAfter()`
checking that a batch writes two documents together.

## Not translated

These become false and are listed in the report:

- `size()` of values other than document fields, documents and wildcards
  (those read `__sizes__` and `context.paramSizes`, which the enforcement
  point fills in); string functions (`lower`, `split`; concatenation only to compare with a part of the path); regular expressions
  beyond literal text, `.*` and a few optional characters (`https?`).
- Floating point numbers. Integer fields work; a document value with a
  fraction is dropped, so rules reading it fail closed.
- `addedKeys()`, `removedKeys()` and `unchangedKeys()`. `changedKeys()` is
  read as `affectedKeys()` and reported as approximate.
- `request.path`, `resource.__name__`, `request.query.orderBy`, map and list
  equality, math, hashing and `latlng` functions.
- `service firebase.storage` (Storage rules are a separate ruleset).

Firestore rejects a query unless the rules hold for every document it could
return. Flyerbase turns list rules into query filters instead
([plans](rules.md#plans-rules-as-query-filters)), so a query that Firestore
would reject returns the allowed documents.
