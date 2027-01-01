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
line. If a translated policy still fails strict schema validation, that
policy is dropped the same way: it becomes `false`, the report names its
line, and the other rules are written. `flyerbase rules check` accepts
whatever the import wrote. Firestore denies on an error, and the translation
keeps that: each comparison is guarded by `has` tests, so a missing field
makes that comparison false, not the whole rule. Negations are pushed down
to the comparisons, so `!(resource.data.x == 1)` is still false when `x` is
missing. An `allow` whose condition is entirely false is dropped.

**Import again if you imported rules before 28 December 2026.** Until then
the import wrote an `||` inside an `&&` without brackets, so
`a && (b || c)` became `a && b || c`, which Cedar reads as
`(a && b) || c`. The same went for `(a || b) && c`, for `x && !(a && b)` and
for `x && (c ? a : b)`. Such a ruleset can let in somebody whom the
Firestore rule keeps out: with
`request.auth != null && (resource.data.open == true || resource.data.b == 'b')`
a guest could read a document whose `b` is `'b'`. The report said
"translated". Run `flyerbase rules import` again with a `flyerbase` built
from this fix or later, compare the new `policies.cedar` with the one you
have, and deploy the new ruleset.

**Update the data service if it ran imported rules before 28 December 2026
(evening).** Until then a create found its own document: `exists()` and
`get()` of the path being created saw the new document, which Firestore
treats as missing. So `allow create: if exists(/databases/$(database)/documents/a/$(id))`
let anybody create the document, and `!exists()` of it refused every create.
Also until then, an agent acting for a user could count or add up (an
aggregation query) documents that the user may not list, because only the
agent's own access was planned, and imported rules let any such agent in
and leave the rest to the user. Now the user's plan is applied as well.
The data service works these lookups out, so the ruleset need not be
imported again: run a `flyerbase-data` built from this fix or later.

**Update the data service and the rules service if your list rules look
documents up.** Until 30 December 2026 an aggregation query didn't load what
a list rule reads with `exists()` or `get()`, and took it for missing. So a
rule that asks whether a document is not there, or takes a default for a field
of it, could count documents that the user may not list. Now such a document is
loaded once for the query. Where its path depends on the document that is
listed, as in `exists(/databases/$(database)/documents/members/$(id))`, the
aggregation is refused. Queries for documents were not affected: they check each
document. An aggregation also goes by the type that a list rule asks for, as in
`resource.data.name is string`. The ruleset need not be imported again.

**Import again if your rules look a document up at a path with
`request.auth.uid` or a field of a document in it, or take a default for a field
of a document that `get()` finds.** In Firestore, a part of the path that isn't
there is an error, and so is the data of a document that isn't there, and an error
refuses the request. Rules that were imported before 30 December 2026 took both for
a document that is missing or empty, so such a rule could let in somebody whom
Firestore keeps out. Import the rules again with a newer `flyerbase`, and deploy the
new ruleset.

**Import again if your rules look a document up at a path with a claim, a nested
claim such as `request.auth.token.job.id`, a nested map field of the document, or
`get('key', 'default')` on the claims or a document map.** A part of the path that
isn't there is an error, so the rule says no, also with `!exists()`. A list, a map
or bytes is an error in the same way. An empty text, `.`, `..` or a text with a
`/` names no document: `exists()` is false, `!exists()` is true, and a rule that
reads a field of `get()` says no. A `/` never leads to a document further down.
Firestore writes a number, `null`, `true` and `false` out as a name, so `42` is
the document `42`. Several rules that ask for the same document read it once for
each request.

**Import again if your rules use a value from a map whose key isn't written out,
in `matches()` or inside a list.** The key can be the caller's id, a claim, a part
of the path or a field, as in `resource.data.roles[request.auth.uid].matches('ad.*')`,
`roles.get(request.auth.uid, 'none')` or `x in [roles[request.auth.uid]]`, also with
`hasAny()`, `hasAll()` and `hasOnly()`. Until this change such a rule compared
something other than the text, so it could let in people whom Firestore refuses.
`matches()` now reads the text, and a list with such a value is reported and lets
nobody in.

**Import again if your rules choose between two values with `condition ? a : b`.**
Until this change, `flyerbase rules import` dropped every rule that chose between
two texts, lists, maps or documents, such as a helper that returns a caller's
roles or `[]`. Those rules now translate, with Firestore's short circuit: only
the side the condition picks counts, and an error on that side, or a condition
that cannot be decided, is a no even under `!`. A picked value that is no list
makes `in`, `hasAny`, `hasAll` and `hasOnly` a no. A use whose meaning cannot
be kept is reported with its line. Import the rules again with a
newer `flyerbase`, and deploy the new ruleset.

**Import again if your rules read an entry of a list**, such as
`resource.data.owners[0]` or `tags[tags.size() - 1]`. Until then the import
dropped each such rule, and every request that needed it was refused.

**Import again if your rules look up a map by a key known at request time**,
such as `resource.data.roles[request.auth.uid]`. Until then the import dropped
each such rule with "index with a computed key", and every request that needed
it was refused.

**Import again if your rules look one document up through another, put a path
segment together with `+`, or use a claim in `getAfter()` or `existsAfter()`.**
A chain of `get()` and `exists()` may read a field at any depth of a looked-up
document, through a function or a `let`, up to five documents. A sixth stays
in the report. A put-together segment may join up to eight texts, `request.auth.uid`,
claims, parts of the path, and fields of the stored or the new document. Nine
parts stay in the report. `getAfter()` and `existsAfter()` take a claim, a
nested claim, and a nested field of the stored or the new document, and they
see the other writes of the same batch. A missing document or field on the
way, a list, a map, bytes or a time, and a join part that is not a text, such
as a number or a reference, are errors, so the rule says no even under
`!exists()`. A number, `null`, `true` or `false`
in a path that is not put together is written as a name. An empty text, `.`,
`..` or a text with a `/` names no document. A list query whose lookup follows
from the caller is allowed or refused as a whole. One whose lookup follows
from the listed document gives only documents the rule allows, or is refused.

**Import again if you use a leading recursive wildcard such as
`match /{path=**}/items/{item}`.** Previously, importing such a rule
created an entity type only for the top-level collection (`items/{item}`)
and left deeper collections unmatched. Importing those rules again with a
newer `flyerbase` covers that collection at every depth alongside any other
matching rules, while rulesets imported before this change keep deciding as
they did until they are imported again.

**Import again if a rule compares a `=**` wildcard**, such as `path ==
'teams/red'` in `match /{path=**}/logs/{id}`. The wildcard stands for a path,
and to Firestore a path never equals a text, so `==` is a no and `!=` a yes.
Imports before this fix compared the text of the path, which could let
somebody in whom Firestore refuses.

**Import again if a rule asks a list about a set**, as in
`['name'].hasAll(request.resource.data.diff(resource.data).affectedKeys())` or
`['a'].hasOnly(resource.data.tags.toSet())`. In Firestore `diff()` and `toSet()`
give a set, a list can only be asked about another list, and so such a rule never
lets anybody in. Until 31 December 2026 the import took it for a check that can
pass. Now it is reported. What was probably meant is
`diff(resource.data).affectedKeys().hasOnly(['name'])`, or
`['name'].toSet().hasAll(...)`. A set in a list is reported too.

**Import again if a rule looks at `keys()` or `size()` inside a map**, such
as `request.resource.data.address.keys().hasOnly(['street', 'city'])` or
`request.resource.data.address.street.size() <= 100`. Until this change the
import dropped such a rule, so nobody could write there. A ruleset imported
before this change still drops those rules until you import the file again.

**Import again if a rule tells a timestamp, bytes or a reference from a
text**, such as `resource.data.at is string`, `raw is bytes`, `ref is path`,
`at == '2026-07-01T00:00:00Z'`, `at in ['…']`, `hasAny`/`hasAll`/`hasOnly`,
`matches()`, or `size()` of bytes. JSON holds each of those kinds as a text;
the type map beside the document ([ADR-0016](adr/0016-firestore-value-types.md))
says which is which. Until this change a timestamp opened a rule that asked
for a text. A document written without kinds has only texts: where a rule
needs a time, a text in the usual form still counts as one, and where it
needs a text, it is a text. A document that has kinds is different: a text
that looks like a time is still a text, and does not compare as a time.
The kinds count for a value chosen with `?:`, for a field named by a
dynamic key, for a name with a dot, and for `int()` or `split()` of what
`get()` finds. A timestamp is no map key. A list query under `v is string`
leaves out those other kinds, and a count of that query does the same. A
timestamp or bytes as a part of the path of
`exists()` or `get()` is an error. Rules imported before this change keep
the old answers until you import the file again.

## How Firestore maps to Cedar

| Firestore | Cedar |
|---|---|
| `match /users/{uid}/posts/{id}` | `resource is Users_Posts` (id `alice/posts/p1`, collection `users`) |
| `match /{document=**}` | the same policy for every entity type it covers, plus a catch-all type |
| `read`, `write`, `get`, `list`, `create`, `update`, `delete` | actions `get`, `list`, `create`, `update`, `delete` |
| `request.auth != null` | `principal is User` |
| `request.auth.uid`, `request.auth.token.x` | `principal.uid`, `principal.token.x` |
| a wildcard such as `uid` | `context.params.uid` |
| a `=**` wildcard such as `path` | a path, not a text: `path is path` is a yes, and `==` with a text, a part of the path or `request.auth.uid` a no (`!=` a yes) |
| `resource.data.x` | `resource.x` |
| `request.resource.data.x` | `resource.__next__.x` |
| `resource.id` | `context.params.__id__` |
| `resource == null`, `resource != null` | `resource` is null on create and on get of a document that is not there (`resource has __keys__` is the stored document). A list only sees documents that are there. Looking into a null `resource` (`resource.data`, `resource.id`, fields, `in`, `keys()`, `size()`) is an error and a no, even under `!`; a true `\|\|` sibling still allows |
| `data.keys().hasOnly([...])` | `[...].containsAll(resource.__next__.__keys__)` |
| `address.keys()`, `address.street.size()`, `keys()` and `size()` of a map or a value at any depth of the stored or incoming document, of a claim, or of a document that `get()` reads, and `keys()` of such a whole document | `context.values.v0`: the enforcement point reads the raw value. `size()` is a text's length, counted as for a top-level field, the bytes of a bytes value, or a list's or map's number of entries. A timestamp or a reference has no size. A map's field whose value is `null` is still one of its keys. A missing field, a parent that isn't a map, `size()` of a number, a boolean or `null`, and `keys()` of anything but a map are a no, even under `!`; a true `\|\|` sibling still allows. The kind of a field is known only when the request comes, so another rule that uses the same field as a text, a list, a number or a map does not turn the request into an error |
| `diff(resource.data).affectedKeys()`, `addedKeys()`, `removedKeys()`, `changedKeys()`, `unchangedKeys()` | `context.diff.affectedKeys` (and `addedKeys`, `removedKeys`, `changedKeys`, `unchangedKeys`): top-level fields partitioned by comparing the stored and proposed documents' actual values after merges and transforms (map key order is ignored, list order matters, `1` equals `1.0`, integers past `2^53` stay exact, and a timestamp differs from a plain text). Native Cedar rules and previously imported rulesets still receive the write's named fields in `context.updateMask` |
| `get(/databases/$(database)/documents/users/$(uid)).data.role` | `context.lookups.r0.role` |
| `exists(...)` | `context.lookups.r0 in Collection::"users"` |
| `exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId))`, a nested claim, a nested document field, or `request.auth.token.get('tenantId', 'none')` | the same lookup, with the path worked out for each request. A missing claim or field leaves the lookup out, so the rule says no even under `!`. A value that can't be a document name names none |
| `get(/databases/$(database)/documents/orgs/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.org))`, a nested field of that document, or the same through a function or a `let` | one lookup per document, up to five in a chain. The enforcement point reads each document in turn. A missing one on the way is an error |
| `exists(/databases/$(database)/documents/members/$(request.auth.uid + '_' + resource.data.team))` | the path is put together for each request, up to eight parts. A part that is missing or not a text is an error. An empty result or one with a `/` names no document |
| `x in list`, `hasAny`, `hasAll`, `hasOnly` | `contains`, `containsAny`, `containsAll`. Where a side is a field of a document, the enforcement point looks in the value and its kind: a timestamp is not in a list of the text that JSON holds |
| `'editor' in request.auth.token.roles`, `request.auth.uid in resource.data.members`, `request.auth.token.role in resource.data.members`, or `hasAny(['editor', 7])`, on a claim, a field or a field that `get()` finds, at any depth | the enforcement point looks in the value as it is, also where it has texts and numbers in one list, and puts the answer in `context.values`. In a map `in` looks among the keys, whatever the value of the key is, also `null`. A number, a boolean or `null` is never a key. A missing field, a text, a number, a boolean or `null` is a no, also under `!`; a true `\|\|` sibling still allows. `x` can be `request.auth.uid`, a claim, a path name, a field, a map lookup or a text. A key with a dot, a quote or a `/` is one key. This works beside `field[x]` and `field.keys()`. A list query gives only documents the rule allows, or is refused. Import again to get it. A ruleset imported before this still looks only in lists, including `roles[uid] in members`, until you import it again. See "Names and numbers in one list" below |
| `x in []` | always no, once `x` evaluates; `!(x in [])` is yes only then, so a missing field, a guest `request.auth.uid` or a missing claim is a no |
| `hasOnly([])`, `hasAll([])`, `hasAny([])` | yes only for an empty list; yes for every list; always no. The same for `keys()` and `affectedKeys()`. A missing, null or non-list value is a no, even under `!` |
| `map.get(key, [])` | a missing field is an empty list. Null, a text, a map or a number is a no, including under `in`, `hasAny`/`hasAll`/`hasOnly` and `size()` |
| `tags == []`, `tags != []` | a missing field makes both a no. Null, a text, a map, a number or a bool is not an empty list, so `!=` is yes |
| `scope == get(...).data.scope`, `tags != ['a', 1, null]`, `roles == request.auth.token.roles`, `meta == {'kind': 'team'}`: `==` or `!=` of any two values, of which one is a field at any depth of a document or of what `get()` finds, a claim, or a list or map of the rules, also passed to a function | `context.values.v0`: the enforcement point compares them. Lists are equal with the same elements in the same order, maps with the same keys and equal values in any order, at any depth. `1` equals `1.0`, `NaN` equals nothing, `null` equals `null`, and values of two kinds differ: `5` and `'5'`, `[]` and `null`, a timestamp, bytes or a reference and the same text. A missing side makes both a no, even under `!`. `count != 5` is a yes too for a field that isn't a number. Two numbers that `get()` finds are still read as numbers, so one of another kind is a no there. Import your rules again to get it |
| `list.size() == 0`, `> 0` | `isEmpty()` |
| `tags.toSet().size()` of a document's field | `__distinct__.tags`: how many different values the list has, as Firestore tells them apart; the enforcement point counts them. For a field that `get()` finds, `size()` and `toSet().size()` are in `context.counts`: the Data API reads the document from the log to count |
| `x is string`, `x is timestamp`, `x is bytes`, `x is path` | `context.values.v0`: the enforcement point reads the value and its kind (ADR-0016). A timestamp, bytes or a reference is no text, so `is string` is no and `!(x is string)` is yes. `is bytes` and `is path` are yes for those kinds. A missing field is a no, even under `!`. A document without kinds has only texts. A claim is never a timestamp |
| `request.time`, `duration.value(1, 'd')`, `timestamp.date(2030, 1, 1)` | `context.now`, `duration("1d")`, `datetime("2030-01-01")` |
| `s.matches(pattern)` (any RE2 pattern Firestore accepts, including character classes, `{m,n}`, alternation, `\d`, `\w`, `\s`, `(?s)`, `(?i)` and `(?m)`), on a field of the new or stored document or of a `get()` document at any depth, a path part, a claim or `request.auth.uid` | `context.values.v0`: the enforcement point matches the whole text. A missing or non-text value is a no, even under `!` |
| `s.trim()`, `s.trim().size()`, `s.trim() == 'ok'`, `s.trim().matches(...)` | `context.values.v0`: `trim()` removes blanks up to U+0020 (spaces, tabs, line ends) from both ends but no others, such as a non-breaking space, and `trim().size()` counts UTF-16 code units as Firestore does |
| `request.resource.data.keys() == resource.data.keys()` | equality of the two `__keys__` sets |
| `getAfter(...).data.order`, `existsAfter(...)`, also with a claim or a nested claim in the path | `context.after.a0.data.order`, `context.after.a0.exists`: the Data API works out every write of the request (a single write, a batch or a transaction, masks and transforms done) before it asks about the first, and reads a document that the request doesn't write as `get` would. A missing claim leaves the lookup out, so the rule says no even under `!existsAfter()` |
| `request.query.limit`, `request.query.offset` | `context.limit`, `context.offset`: what the client asked for, also if the query is read in pages. Without a limit there is none (`null` in Firestore), and the offset is 0 |
| `request.resource.data.team == (request.auth != null ? request.auth.token.team : null)`, also in a function, and `c ? null : value` | only the side that `c` picks counts. A field compared with a claim, or either with `null`, at any depth, is compared by the enforcement point's encoding of both (`context.values`), so a missing field or claim is a no for `==` and `!=`, a null one equals `null` and differs from any text, and a claim of any type is no error |
| `c ? a : b` where `a` and `b` are texts, numbers, yes or no, lists (including `[]`), maps or documents, from a literal, a claim, a document or a function parameter | only the side that `c` picks counts. The result can be compared, ordered, used with `in`, `hasAny`, `hasAll` and `hasOnly`, calculated with, have a field read from it, go through further functions, and stand inside another choice. An unreadable picked side, or a condition that cannot be decided, is a no for `==`, `!=` and under `!`. Sides of different kinds get Firestore's answer for the side that is picked. A picked value that is no list, `null` included, makes `in`, `hasAny`, `hasAll` and `hasOnly` a no, even under `!`. Looking into a missing `resource` on the picked side is a no. A use Cedar cannot keep, such as ordering texts or joining two chosen texts with `+`, is reported with its line and not counted as translated. A list query or a count whose rule chooses by the stored document gives only documents the rule allows, or is refused |
| `id[0:2] == 'aa'`, `x[1:]`, `x[:3]` (a range of a path part, a document field or claim at any depth, or `request.auth.uid`, compared by `==` or `!=`) | `context.values.v0 == "aa"`: the enforcement point cuts the text, in UTF-16 units as Firestore does, and leaves the value out where Firestore fails (the text is too short, a given start is not before its end, the end is 0 or before the start), so the rule says no |
| `id == request.auth.uid + '-' + request.resource.data.code` (a part of the path compared by `==` or `!=` with up to eight texts, `request.auth.uid`, claims, parts of the path and fields of the new document, at any depth, joined by `+`) | `context.params.id == context.values.v0`: the enforcement point joins the texts for each request. A part that is missing or not a text leaves the value out, so the rule says no |
| `roles[request.auth.uid]`, `roles.get(request.auth.uid, '')`, and a field of that value, in the stored or proposed document, a claim, or a document that `get()` reads. The key is `request.auth.uid`, a claim, a path name or a text field. A key is one name, also with a dot in it | `context.values.v0`: the enforcement point looks the key up. A missing key, a missing map, or a map that is a list or a text is a no for `==`, `!=`, `in`, `is` and a field read, even under `!`. A present value of another kind makes `== 'editor'` false and `!= 'editor'` true. `get()` uses the default only when the map is there and the key is not. A key that is worked out, and an index in an index stay dropped. A list query whose rule needs such a lookup gives only documents the rule allows, or is refused |
| `owners[0]`, `items[2].price`, `tags[tags.size() - 1]`: an entry of a list by its position, or the last one, and a field of that entry, in the stored or proposed document, a claim, or a document that `get()` reads | `context.values.v0`: the enforcement point reads the entry as it is stored, and tells its kind. It can be compared, ordered as a number, calculated with, or stand alone as a yes or no, and it works with `is`, `in`, `hasAny` and the like, `size()`, `keys()` and `get()`. A position that the list doesn't have, a missing field, or a value that is no list is a no, also under `!`. In a text, the position names a character. A list query whose rule needs an entry of the stored document gives only documents the rule allows, or is refused |
| `map.get('tenantId', null)`, compared by `==` or `!=`, with `is`, or in `in` | `context.values.v0`: the enforcement point reads the map as it is stored. A missing key gives `null`, as a key that is there as `null` does, and `is string` is false for both. A map that is missing itself is a no, also under `!` |
| `map.get('options', {}).get('mode', 'light')` | if `options` is missing, the second `get()` gives its default. If `options` is there and is no map, the rule says no |
| `map.get(['profile', 'plan'], 'free')` | the names are walked one at a time. The default counts if one of them is missing, or if something on the way is no map. A last value that is there counts, also `null`. A name with a dot is one name |
| `resource.data.get('org', null) == request.resource.data.get('org', null)` | the enforcement point compares what the two give. Two missing or null ones are equal |
| functions and `let` | inlined at each call |

Names with two leading and trailing underscores are reserved in Firestore,
so `__keys__`, `__next__` and `__id__` never clash with a document field.

Firebase's server SDKs bypass Security Rules, so by default the ruleset
permits Flyerbase workloads everything (`-no-workloads` turns that off). That
includes documents that no match statement covers, such as a collection that
only your server uses: a workload of the project can read, write, query and
count them, and everybody else is refused. After `-no-workloads` they are
closed to workloads too. Listing the ids of collections is no matter of the rules, as
in Firestore: workloads may do it either way. The import writes which of the two it is into
`paths.json`. A ruleset that was imported before Flyerbase did so still refuses
workloads there: import your rules again to let your server in. An
agent acting for a user gets that user's access (`-no-delegated-agents`
turns that off); the Data API evaluates the user as well, so this never
widens anything.

## Install it with the chart

`flyerbase-env` enforces an imported ruleset with one value, `rules.imported`.
Import, then give the chart all three files:

```sh
flyerbase rules import -out rules firestore.rules
helm upgrade --install shop-prod deploy/charts/flyerbase-env -n fb-shop-prod -f values.yaml \
  --set rules.imported=true \
  --set-file rules.files.schema\\.cedarschema=rules/schema.cedarschema \
  --set-file rules.files.policies\\.cedar=rules/policies.cedar \
  --set-file rules.files.paths\\.json=rules/paths.json
```

Leave `data.types` empty: `paths.json` says which type each path has. Three
services load the ruleset, and none of them starts without a `paths.json` that it
can read:

| Service | What it does with it |
| --- | --- |
| `flyerbase-rules` | Decides, and reads the documents that `get()` and `exists()` name. |
| `flyerbase-data` | Shapes the requests for documents, queries and batches. |
| `flyerbase-realtime` | The same for listeners. With `realtime.embedded`, `flyerbase-data` does this too. |

The Firestore-compatible endpoint asks these two, so it needs nothing of its own.

Kubernetes keeps at most 1 MiB in a ConfigMap, and Helm about as much in a whole
release. Publish larger rulesets as a [signed bundle](rules.md#bundles), up to 8 MiB:

```yaml
rules:
  imported: true
  bundle:
    ref: ghcr.io/acme/shop-rules@sha256:...
    identity: ^https://github\.com/acme/shop/\.github/workflows/rules\.yml@refs/heads/main$
```

The engine pulls it itself. The other two get it from an init container that checks
the same signature, so their pods need to reach the registry as well.

### Changing the rules

The engine takes new files from the ConfigMap by itself, up to about a minute later,
and the policies and `paths.json` always change together. Each request to the engine says which
`paths.json` it was shaped with. If the ruleset that decides it has another one, the
engine evaluates nothing and names the one it wants (status 409). The service fetches
that one from the engine, shapes the request again and asks again. So a change, a
rollback and a canary (`rules.rolloutsBucket`) need no restart, and each request is
decided wholly by the old rules or wholly by the new ones. `flyerbase_rules_manifest_mismatches_total`
counts the requests that were asked again: a few with each change, and in a
canary one for each request that the candidate decides.

In a shadow or a canary, the ruleset that doesn't decide is evaluated too, with its own
`paths.json`: the engine says in its answer which one it needs, and the service shapes the
request once more and sends it to `POST /access/v1/shadow`. This never changes an answer, but
each request takes one more call to the engine as long as the two files differ, and
waits 2 seconds for it at the most. A path that only one of the two rulesets covers counts as a denial by the other.

Some evaluations are left out, and `flyerbase_rules_shadow_skipped_total{candidate}` counts them.
Look at it before you take "no divergence" for an answer:

- writes in a batch, if only the shadow uses `getAfter()` or `existsAfter()`
- what took too long, or failed on the way

Two things aren't compared and aren't counted: the filter that the rules add to a query (the
documents it finds are compared), and a server's access to a path that the deciding ruleset
doesn't cover, because the engine isn't asked about it.

`paths.json` counts into the ruleset's revision. It didn't in earlier versions, so an
imported ruleset gets a new revision once. Bundles and rollouts that name the earlier one still work.

## What the enforcement point does

`firestore.Manifest.Request` builds the rules request for a document
operation: the resource entity with the stored document's fields, the
proposed document under `__next__`, `__keys__` for both, the bound
wildcards and the lookup ids. A missing document has no `__keys__`, so
imported rules can tell `resource == null` as Firestore does.

In a batch, a transaction and the Firestore endpoint the rules come before
preconditions, as in Firestore, so an answer never tells a caller more than the
rules do. A create of a document that exists, or an
update or delete of one that doesn't, is a 403 for a caller whom the rules
refuse, and a 409 or 404 only for one whom they allow. A get of a missing
document through the Firestore endpoint is a 403 in the same way. The Data API's
own requests for a single document answer 404 for a missing one without asking
the rules. A `GET` with `missing=rules` asks them.

`test/rules-rest` holds this to the Firestore emulator. It sends the same
requests to both with the same rules, from six callers, for documents that are
there and that aren't, and compares the status, the error code, what was read
and what is stored afterwards. To run it on your computer, start the Firestore
emulator and a Postgres, and call
`FIRESTORE_EMULATOR_HOST=127.0.0.1:8085 test/rules-rest/run.sh <postgres URL>`.

The Data API drops fields whose values don't fit the
schema, so a rule that reads one fails closed, as a type error does in
Firestore. `Manifest.PlanQuery` does the same for a query on a collection.

In a write, `request.time` is the time that the write's server timestamps get, to
the millisecond, also if the rules service runs elsewhere with a clock of its own.
So `request.resource.data.createdAt == request.time` lets only a
`serverTimestamp()` through. All writes of a batch or a transaction have one time.
The Data API sends it to the rules service, so update both. In a read it is the
time of the request.

A claim (`request.auth.token.x`) of another form than the rules expect, also one
inside another claim, touches only the expressions that read it. The rest of the
rules decide as usual:

- In a list where the rules expect texts, `in`, `hasAny`, `hasAll`, `hasOnly` and
  `size() > 0` see the other values too: `'a' in ['a', 7]` is yes, and
  `['a', 7].hasOnly(['a'])` is no.
- `x == 'a'` is no for a claim that isn't a text, and `x != 'a'` is yes. Both are no
  if the claim is missing. Numbers and booleans are compared in the same way.
- `x is string`, `x in ['a', 'b']`, `'x' in request.auth.token` and
  `request.auth.token.get('x', false)` see what the claim is. A claim of another form is
  there, so `get()` doesn't answer with the default.
- Anything else that reads the claim says no, also under `!`: `in` with a claim that is no
  list and no map, `<` with a text, or a condition that is a number.

Where Firestore would say yes and Flyerbase can't tell, the answer is no. That is so for
a list with values of several types where the rules look for booleans, fractions or
values of the document.

If your rules were imported before Flyerbase did this, import them again. Until then a
claim of another form still makes the Data API refuse the whole request.

The same goes for the fields of a document that `get()` finds: `get(…).data.n == 5` is
false while `n` is a text, and the other side of an `||` still decides.

**Names and numbers in one list.** One claim or field can be a list for one user and a
map for another, and a list can have texts and numbers in it. Rules that look for a
text, `request.auth.uid`, a wildcard of the path or a whole number see each of these as
Firestore does:

- `'editor' in request.auth.token.roles` is yes for `['editor', 7]` and for
  `{editor: true}`, where it looks among the map's keys. The same holds when `x`
  is a claim, a field or `roles[key]`. `0 in {"0": 1}` is a no, also under `!`.
  It is a no, also under `!`, if the value is neither a list nor a map, or is
  missing.
- `hasAny`, `hasAll` and `hasOnly` see all the values of the list: `['a', 7]` has any
  of `['b', 7]`, and not only `['a']`. On a map they are a no, also under `!`.
- `7` and `'7'` are never the same, and `7` is the same as `7.0`.
- Rules can look for a text in one place and for a number in another, in the same list.

A rule that looks for a boolean, `null` or, beside texts, a fraction in such a list is
still reported and left out. If your rules were imported before Flyerbase did this,
import them again with a newer `flyerbase`, and deploy the new ruleset.

To enforce an imported ruleset, mount the same directory into both services:

- `flyerbase-rules -rules DIR -imported -nats URL -project P -env E`, which takes from
  `paths.json` which documents the rules look up, for `get()` and `exists()`. As in
  Firestore, they see every write that was committed before the request
  ([Entities](rules.md#entities)). With `-storage-rules`, the same service serves the
  app's imported Storage rules too ([Documents and files together](rules-storage.md#documents-and-files-together)).
- `flyerbase-data -firestore-ruleset DIR` (and `flyerbase-realtime`, with the same
  flag), which reads `paths.json` and
  replaces `-types`. Every document path, subcollections included, gets the
  type of its match statement; a path no match covers is denied. Queries
  plan with the bound wildcards, so `match /users/{uid}/notes/{n}` with
  `allow list: if request.auth.uid == uid` lists a user's own notes.

A query on a collection group, such as every session's `feedback`, needs a match
that covers the whole group, as in Firestore: `match /{path=**}/feedback/{id}` or
`match /{document=**}`. Its `allow list` decides alone, for queries, counts, sums and
listeners. A match on one place, such as `match /sessions/{s}/feedback/{id}`, neither
opens such a query nor adds documents to it, and `path` and `id` have no value in one.
A workload gets every document of the group. It may also query a group that no match
covers anywhere, but not one that only matches on one place cover. If a policy that
you added yourself forbids documents of one of those places, the query on the group is
refused.

Rules that ask for a list without repeats, such as `tags.size() ==
tags.toSet().size()`, let lists with repeats through if they were imported before
Flyerbase counted the different values: `toSet().size()` was taken for the list's
plain size. If your rules use `toSet().size()`, import your rules file again. A list
that holds NaN or another value that can't be told apart from others has no such
count, so a rule that asks for it says no.

## Try your app with them on your computer

`flyerbase-emulator` runs an app under its own imported rules, with nothing
else to set up:

```sh
flyerbase rules import -out rules firestore.rules
flyerbase-emulator -firestore-ruleset rules \
  -firestore 127.0.0.1:8080 -firestore-http 127.0.0.1:8081
```

Point the Firebase SDKs at it as at Firebase's Firestore emulator
([firestore-api.md](firestore-api.md)). Documents, queries, listeners and
transactions are decided as `flyerbase-data -firestore-ruleset` decides them.

Tests written with `@firebase/rules-unit-testing` run against the same
emulator. A project's test script needs these two lines:

```sh
export FIRESTORE_EMULATOR_HOST=127.0.0.1:8080
npm test
```

The `-firestore` address answers gRPC and HTTP (REST, WebChannel, and the
emulator routes that load rules and clear documents). `-firestore-http`
still serves REST and WebChannel as before. `flyerbase-firestore` has
neither emulator route.

What still differs from Firestore: Firestore refuses a query that could
return a document the rules refuse, and Flyerbase may answer it with the
allowed documents only. Tests of Storage rules are not part of this.

- An unsigned token, such as the web SDK's `mockUserToken`, is the user it
  names, and `request.auth.token` is all that it says, custom claims included.
- The Admin SDKs, which send `Bearer owner`, are your app's server: the rules
  don't block them, unless you imported with `-no-workloads`.
- The flag replaces `-rules` and `-types`. The emulator doesn't start with
  either of them beside it, nor if the directory has no `paths.json` that it
  can read.

After a change to `firestore.rules`, import again into the same directory. The
emulator takes the new rules within about a second and says so in its log. If it can't read
them, it keeps the old ones and logs why. It does the same with `-rules`.

## Compare with what Firestore says

`flyerbase rules replay` asks an imported ruleset what Firestore was asked, and
names each case where the two don't agree. It needs no server and no network:

```sh
flyerbase rules replay -strict -cases cases.jsonl -firestore answers.jsonl rules/
```

```text
other-edits        now yes
guest-lists        now no   known: guests have to sign in from May on
owner-reads-draft  no answer
12 cases: 9 agree, 1 now yes, 0 now no, 1 no answer, 0 can't ask, 1 known
```

The file of `-cases` has a request on each line, with all documents that matter
to it (here on several lines, to read it more easily):

```json
{"id": "owner-edits",
 "auth": {"uid": "alice", "claims": {"team": "red"}},
 "documents": {"posts/p1": {"owner": "alice"}},
 "writes": [{"update": "posts/p1", "data": {"title": "Hi"}}],
 "known": "why it is fine that the two don't agree"}
```

- Without `auth` it is a guest who asks. `claims`, `documents` and `known` can be
  left out too.
- There is either `get`, with a document's path, or `writes`. A write is a
  `create`, a `set`, an `update` or a `delete`, and all but the last have `data`.
  Its names are whole names: `a.b` is one field. All writes of a case are one
  batch, so one that is refused refuses them all, and `get()` and `exists()` find
  what was there before it.
- A whole number is an integer, and one with a point or an exponent a double.
- A write can name fields that get the server's time, as `serverTimestamp()` gives
  it: `{"create": "posts/p1", "data": {"title": "Hi"}, "serverTimestamps": ["createdAt"]}`.
  They are whole names of top-level fields that aren't in `data`, and a `delete` has
  none. The time is that of the answer, `at`, which is `request.time` too.

Firestore's own answers come from its emulator, which runs on your machine
(`firebase emulators:start --only firestore`):

```sh
flyerbase rules record -cases cases.jsonl -out answers.jsonl -emulator 127.0.0.1:8080 firestore.rules
```

It gives the emulator the old rules file, in a project of its own there, and asks
about each case: it empties that project, puts the case's `documents` there past the
rules, and then sends the request as the case's user. Without `-emulator` the address
is in `FIRESTORE_EMULATOR_HOST`, and it has to be one of this machine. Only a refusal by
the rules is a no. What fails for another reason, such as an update of a document that
isn't there, is an `error`. The file is written once all cases were asked, so if
something stops it, the one from before stays.

The file of `-firestore` has these answers, in any order. The rules' time is
the answer's `at`. An answer can have an `error` in place of the other two:

```json
{"id": "owner-edits", "allowed": true, "at": "2026-12-28T15:00:00Z"}
```

Empty lines and lines that begin with `#` are skipped in both files.

| It says | when |
| --- | --- |
| `now yes` | Firestore said no, and these rules say yes |
| `now no` | Firestore said yes, and these rules say no |
| `no answer` | the other file has no answer to the case, or an error |
| `can't ask` | a path isn't one of a document, or the case creates a document that is there or updates one that isn't |

The rules are asked by the Data API's own code. So what the Data API refuses
before the rules decide is a no here too.

With `-strict` the command fails, after the same report, unless each case agrees,
or differs and has `known`. With `-json` it prints an object with `cases`, `agree`
and `rest`, the cases that don't agree. What it prints never has a claim, a
document's value or the words of an `error`, so it can be shown in CI.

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

- `size()` of values other than document fields, nested fields, claims,
  documents, wildcards and `trim()` (those read `__sizes__`, `__distinct__`,
  `context.counts`, `context.paramSizes` and `context.values`, which the
  enforcement point fills in), such as a field that `getAfter()` reads, or, in
  a rule for `list`, a top-level field that `get()` reads; `diff()` of a map
  that is not the document itself; string functions (`lower`, `split`;
  concatenation only to compare with a part of the path); a `matches()`
  pattern that is not a literal, or that is not valid RE2 (lookarounds,
  backreferences); `matches()` or `trim()` of a range.
- Other uses of a range such as `x[1:3]`: a range of a list, a map, a
  range, a `get()` document or a `=**` wildcard; a bound that is computed, a
  fraction or no number; `in`, `is`, `size()`, `matches()`, `+` and `<` on a
  range; a range compared with a number or `null`, alone as a condition, or
  in the path of `exists()`. A range compared by `==` or `!=` with a text is
  translated, at any depth of a field or claim (see the table above).
- Other ways of joining texts with `+`: more than eight parts, a part that
  is no text, a field or claim, path part or `request.auth.uid` (a number,
  a call such as `lower()`, the whole document, a `=**` wildcard), and a
  joined text compared with anything but a part of the path. At most eight
  parts are joined. A `get()` or `exists()` path may join stored document
  fields as well; nine parts in that path stay untranslated.
- A chain of more than five documents in `get()` or `exists()`.
- Other uses of a `=**` wildcard: `size()`, `matches()`, one part of it
  (`path[0]`), in a list, and compared with a document's field.
- Other entries of a list than one at a position that the rules name, or the
  last one: a position that is worked out (`tags[resource.data.i]`,
  `tags[tags.size() - 2]`), the size of another list, an entry of an entry, one
  of what `getAfter()` reads, of a part of the path or of `request.auth.uid`;
  and `matches()`, `split()`, `+` with a text, or a path with an entry in it.
- `map.get()` with a key that is only known when the request comes, or, where a list
  of names or another `get()` is involved, with a map with something in it as the default.
- Floating point numbers. Integer fields work; a document value with a
  fraction is dropped, so rules reading it fail closed.
- `request.path`, `resource.__name__`, `request.query.orderBy`, math, hashing
  and `latlng` functions.
- `==` and `!=` between a whole list or map and a value that the enforcement
  point can't work out: `keys()` and the like beside a list of the rules, a
  range, a joined text, a duration, `request.time` or what `getAfter()` reads.
  A list query is refused if it needs to know whether a whole list or map of the
  stored document equals another value. One whose rule asks a stored list and an
  empty one something returns only documents that the rule allows, or is refused.
- `service firebase.storage` in the same file. The report names it as skipped: put it
  in a file of its own and [import that](rules-storage.md) for the Storage API.

Firestore rejects a query unless the rules hold for every document it could
return. Flyerbase turns list rules into query filters instead
([plans](rules.md#plans-rules-as-query-filters)), so a query that Firestore
would reject returns the allowed documents.

For queries, listeners and counts:

- **What is the same for all documents is decided first:** claims,
  `request.auth.uid`, the wildcards of the collection's path, the query's limit, and
  each `get()`, `exists()`, `getAfter()` or `existsAfter()` whose path has only such
  parts, including a claim, a nested claim, `get()` with a default on the claims,
  a chain of looked-up documents, or a put-together path that does not read the
  listed document.
  A query under a rule that looks up the caller's membership is so allowed or
  refused as a whole.
- **A stored field becomes a filter** where a rule compares it with a claim, a
  looked up field or a constant (`==`, `!=`, and `<`, `<=`, `>`, `>=` with a
  constant), asks for it in a list claim, asks whether it is there, null or of a type
  (`is string`), or whether a list has a value.
- **Other uses of the stored document can't be a filter:** `matches()`, `trim()`,
  ranges, `size()`, a comparison of times, the document's id, and a look-up whose path
  has a field or the id in it, including a chain that reads such a field. A query whose rules all need one is refused, and the
  refusal names the rules. Where one is a side of `||`, or another rule allows part,
  the query finds what the rest allows, and `omittedRules` in the
  [reply](data-api.md#queries) names the rule that was left out. Firebase's SDKs have no
  place for that, so the Firestore endpoint logs it, and sends it as the gRPC trailer
  `flyerbase-omitted-rules`.
- **`!exists()` with the document's id or a field in the path** works in a query, since
  the Data API holds each document that it finds against the rules once more. It names
  the rule in `omittedRules` all the same. A count doesn't look at the documents and is
  refused.

A list whose rules look at `keys()` or `size()` inside a map of the stored
document never shows a document that the rule keeps out: the plan may refuse
the query rather than guess.
