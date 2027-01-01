# Rules engine

`flyerbase-rules` is the only component that makes access decisions. Every
enforcement point (gateway, Data API, Storage API, realtime gateway and the
function SDK) asks it. Code lives in [`internal/rules`](../internal/rules) and
[`cmd/flyerbase-rules`](../cmd/flyerbase-rules). It uses
[cedar-go](https://github.com/cedar-policy/cedar-go), so it is pure Go.

## Rulesets

A ruleset is a directory with one `*.cedarschema` and any number of `*.cedar`
files. When it loads:

- Every policy is validated against the schema in strict mode. A rule that names
  a field that cannot exist fails here, not at request time.
- Each policy is identified by its `@id` annotation. Reasons and the decision log
  show that id.
- The revision is `rs-` followed by a hash of the files, so the same rules always
  get the same revision.

The service polls the directory, or reloads on SIGHUP. A ruleset that fails
validation is logged and ignored, and the live one keeps serving. Releasing new
rules is an atomic pointer swap. Staged rollout (shadow, then canary) is in
[rollouts](rollouts.md).

With `-storage-rules DIR`, the service serves imported Storage rules beside
`-rules`: requests about files go to them, all others to `-rules`, and
`/healthz` shows one revision for both. See
[Documents and files together](rules-storage.md#documents-and-files-together).

### Bundles

A ruleset can be published as an OCI artifact, so it lives in a registry
next to the images, pinned by digest:

```sh
flyerbase ruleset push examples/quickstart/rules us-east1-docker.pkg.dev/acme/rules/quickstart:main
# us-east1-docker.pkg.dev/acme/rules/quickstart@sha256:3f…  rs-283b0796a7d6
flyerbase ruleset pull us-east1-docker.pkg.dev/acme/rules/quickstart@sha256:3f… ./rules
```

The artifact is one tar layer of the ruleset's `.cedarschema`, `.cedar` and
`.json` files, and its manifest names the revision in the
`dev.flyerbase.ruleset.revision` annotation. `pull` only takes a digest,
writes only those file types into an empty directory, validates the
ruleset, and refuses it unless the files hash to the revision the manifest
names. The same files always push to the same digest.

Sign a bundle keylessly, the way our images are signed
([supply chain](supply-chain.md)), and check the signature before using it:

```sh
cosign sign --yes us-east1-docker.pkg.dev/acme/rules/quickstart@sha256:3f…
flyerbase ruleset verify \
  -identity '^https://github\.com/acme/app/\.github/workflows/rules\.yml@refs/heads/main$' \
  us-east1-docker.pkg.dev/acme/rules/quickstart@sha256:3f…
flyerbase ruleset pull -identity '^https://github\.com/acme/app/…$' us-east1-docker.pkg.dev/acme/rules/quickstart@sha256:3f… ./rules
```

`verify` reads the Sigstore bundles that cosign attaches to the digest as
OCI referrers, and passes if one is a signature over that digest from a
certificate whose identity matches `-identity` and whose issuer is
`-issuer` (GitHub Actions by default), logged in Rekor. It checks against
the public good Sigstore trust root, fetched over TUF. `pull -identity`
verifies first and writes nothing unless that passes.

The rules engine can serve a signed bundle instead of a mounted directory.
In the chart:

```yaml
rules:
  bundle:
    ref: us-east1-docker.pkg.dev/acme/rules/app@sha256:3f…        # live
    candidate: us-east1-docker.pkg.dev/acme/rules/app@sha256:9a…  # optional, to shadow or canary
    identity: ^https://github\.com/acme/app/\.github/workflows/rules\.yml@refs/heads/main$
```

At start, `flyerbase-rules -rules-bundle REF -candidate-bundle REF
-bundle-identity RE` verifies each bundle's signature, pulls it into
`-bundle-dir`, and serves it as `-rules` and `-candidate-rules`. If a bundle
is unsigned, signed by another identity, or doesn't hash to its revision,
the engine doesn't start, and the running pods keep serving. A new digest in
the values is a new rollout of the pods. Release pointers name revisions as
before, so a candidate bundle canaries like a candidate directory. On GKE
the pod's workload identity reads Artifact Registry; the engine needs egress
to the registry and to `tuf-repo-cdn.sigstore.dev` for the Sigstore trust
root.

The `Ruleset bundles` workflow signs a bundle with real keyless cosign and
verifies it with these commands, so the format cosign writes stays the
format this verifier reads.

## API

The API follows the OpenID AuthZEN Authorization API 1.0.

| Endpoint | Purpose |
|---|---|
| `POST /access/v1/evaluation` | One decision |
| `POST /access/v1/evaluations` | A batch of decisions, answered in order. What several of them need is loaded once |
| `POST /access/v1/shadow` | Flyerbase extension: requests that are already decided, shaped for an imported ruleset [in shadow](rules-firestore.md#changing-the-rules). The answer goes to the decision log |
| `POST /access/v1/plan` | Flyerbase extension: which resources of a type are allowed, for queries |
| `GET /access/v1/manifest` | Flyerbase extension: the `paths.json` of the live [imported ruleset](rules-firestore.md#changing-the-rules), or with `?id=` of the live or candidate one that has this id |
| `GET /healthz` | Liveness, plus the live revision |

```json
{"subject": {"type": "User", "id": "bob"},
 "action": {"name": "get"},
 "resource": {"type": "Post", "id": "shared"}}
```

```json
{"decision": true,
 "context": {"id": "01MA…", "rulesetRevision": "rs-758e378ff4ea",
             "reasons": ["shared-with"], "tookMicros": 40}}
```

Moving from Firestore? `flyerbase rules import firestore.rules` writes a
ruleset from Firestore Security Rules: see [Importing Firestore Security
Rules](rules-firestore.md).

## Asking on your own computer

`flyerbase rules ask` puts one question to a ruleset, without a server:

```sh
flyerbase rules ask -entities data.json rules/ User::bob get Post::shared
yes: "shared-with" allows it
flyerbase rules ask -entities data.json rules/ User::alice delete Post::shared
no: "keep-locked" forbids it
flyerbase rules ask -entities data.json rules/ User::carol get Post::shared
no: no policy allows it
```

The question is WHO, the action and WHAT. WHO and WHAT are written `TYPE::ID`;
the type ends at the first `::`, and the id can have any characters. The file
stands for the database. It is a JSON array of `{type, id, properties,
parents}`:

```json
[{"type": "User", "id": "bob"},
 {"type": "Post", "id": "shared",
  "properties": {"owner": "alice", "readers": ["bob"], "locked": true}}]
```

Two flags ask about a change, as the Data API would for that write:

```sh
flyerbase rules ask -entities data.json -fields title,meta.rank rules/ User::bob update Post::shared
yes: "edit-text" allows it
flyerbase rules ask -entities data.json -document '{"owner": "bob"}' rules/ User::bob create Post::new
yes: "own-post" allows it
```

- `-fields` names the fields that an `update` changes, as the Data API's
  `updateMask` does: paths separated by commas, with backticks around a name
  that isn't an identifier. The flag can be there more than once. The rules
  hear the top-level field of each in `context.updateMask`, here `title` and
  `meta`. Without the flag, an `update` is an error if a policy whose scope
  takes in the question looks at `context.updateMask`; the error names it.
- `-document` has the fields of the document that a `create` makes, as one JSON
  object. The document needn't be in the file. If it is, only its parents there
  count.

Neither flag works with rules [imported from Firestore](rules-firestore.md),
for which the Data API makes another request.

The answer is the engine's for a request with no other context but
`context.now`. It loads from the file what it would load from the database
([Entities](#entities)), and what the question doesn't lead to plays no part. The answer begins with
`yes` or `no` and names every policy that decided it. Both exit with 0.

Where there is no answer, the command prints nothing but an error and exits
with 1: for somebody, a document, a type or an action that the file or the
ruleset doesn't know, for data that doesn't fit the schema, for a change that a
flag can't describe, and for an action that needs more context than this.

### Ask about a file

A question about a file needs only its path. The command describes the file and every
folder above it as the [Storage API](storage.md) does, so neither has to be in the data file:

```sh
flyerbase rules ask -entities data.json -size 2048 -type image/png rules/ User::alice writeObject StorageObject::users/alice/a.png
yes: "owner-files" allows it
flyerbase rules ask -entities data.json -size 2048 -type image/png rules/ User::bob writeObject StorageObject::users/alice/a.png
no: no policy allows it
flyerbase rules ask -entities data.json rules/ Guest::anon readObject StorageObject::public/logo.png
yes: "public-files" allows it
```

- `-size` is the size in bytes and `-type` the content type. Without one of them, the
  question is an error if a policy whose scope takes in the question looks at it; the
  error names the flag and the policy.
- `-owner-folders` names the top-level folders whose second part is the owner's uid,
  separated by commas, as the storage service's flag does. Without it, that is `users`.
- A path that the Storage API refuses is an error, such as one with `..` in it.
- `readObject` asks about the file itself, so `context.listing` is false.
- If the data file describes the file itself, that description counts, and `-size` and
  `-type` are errors.

### Test your rules from a file

`flyerbase rules test` asks a whole file of such questions, for example before
every deploy. Each line has the answer that you expect, WHO, the action and WHAT:

```text
# posts.questions: who may read what was shared
yes User::bob   get Post::shared
no  User::carol get Post::shared      # not a reader
yes User::bob   get "Post::summer party"
```

A word with a space in it goes in double quotes, as a JSON string. From a word
that begins with `#`, the rest of the line is a comment. Empty lines are fine.

```sh
flyerbase rules test -entities data.json rules/ posts.questions
```

It prints each question that doesn't come out as expected, with its line, what
you expected and what `rules ask` answers, and a count at the end:

```text
posts.questions:3: no  User::carol get Post::shared      # not a reader
  expected no, got yes: "public-read" allows it
posts.questions:4: yes User::bob   get "Post::summer party"
  expected yes, got no answer: data.json has no "Post::summer party"
1 of 3 as expected
```

A question without an answer counts as failed, also where you expect no: a
misspelled name would else look like a rule that works. So does a line that isn't
a question. All questions are asked, and if any failed, the command exits with 1,
so that it can stop a build. A file without a question is an error too.

A question about an `update` or a `create` can end with `with` and the change:

```text
yes User::bob update Post::shared with title,meta.rank
no  User::bob create Post::mine with {"owner": "alice"}   # not in somebody else's name
```

After `update` come the fields that change, as in `-fields`. The list is one word, so
with a space or a double quote in it, it goes in double quotes. After `create` comes
the new document, as in `-document`: one JSON object on the same line, as it is and
not in double quotes. The answer is that of `rules ask` with that flag.

A question about a [file](#ask-about-a-file) can end with `with`, its size and its type:

```text
yes User::alice writeObject StorageObject::users/alice/a.png with 2048 image/png
no  User::bob   writeObject StorageObject::users/alice/a.png with 2048 image/png
```

#### See which rules your questions miss

A mistake in a policy that no question touches goes unnoticed. With `-coverage` the
command also names those policies, after the count:

```sh
flyerbase rules test -entities data.json -coverage rules/ posts.questions
```

```text
4 of 4 as expected
3 of 5 policies decided an answer, not these:
  "keep-big"
  "policies:policy4"
```

A policy counts if it is one of those that `rules ask` names for a question that came
out as expected, whether the answer was a yes or a no. So a no because no policy allows
it touches none, and a question that failed touches none either.

`-min-coverage 80` makes the command exit with 1 as well if less than 80 percent of the
policies count, so that a build stops when new rules come without questions. It takes a
number from 0 to 100, isn't rounded, and works with or without `-coverage`.

### See whom new rules affect

Before new rules go live, `flyerbase rules compare` asks them and the old ones the same
questions, and prints where the answers differ:

```sh
flyerbase rules compare -entities data.json old/ new/
```

```text
now yes: User::bob get Post::news   # "public-read" allows it
now no: User::carol delete "Post::summer party"   # no policy allows it
only the old rules have the action "archive"
only the new rules have the action "publish": 3 of 12 answers are yes
only the new rules answer: User::bob get Post::draft: yes
only the old rules answer: User::bob update Post::news: no
2 of 120 answers differ
without an answer in either: 4, the first is User::bob update Post::shared: name the fields that the update changes with -fields: the answer depends on them, by "edit-text"
```

It asks about each action of the new rules: may everybody in the file do it with each
document there, if the schema of the old rules or that of the new ones has the action for
the two types. An answer is what `rules ask` says without its flags `-fields` and
`-document`.

- `now yes` and `now no` are the questions that both answer, but not alike. After the `#`
  comes what decides it in the new rules. The same answer from another policy doesn't
  differ.
- Of an action that only the new rules have, it says how many answers there are and how
  many are yes. About one that only the old rules have it asks nothing.
- `only the old rules answer` and `only the new rules answer` are questions for which
  `rules ask` ends with an error with the other ones.
- The last line counts the questions that neither can answer, and says why the new rules
  can't answer the first.

The names are written as in a file for `rules test`, so a question can go straight there.

With `-json` it prints one JSON object with the same in it (here with line breaks):

```json
{"answers": 120,
 "differ": [{"who": "User::bob", "action": "get", "what": "Post::news", "now": "yes", "by": ["public-read"]}],
 "actions": [{"action": "archive", "only": "old"}, {"action": "publish", "only": "new", "answers": 12, "yes": 3}],
 "onlyOne": [{"who": "User::bob", "action": "get", "what": "Post::draft", "only": "new", "answer": "yes"},
             {"who": "User::bob", "action": "update", "what": "Post::news", "only": "old", "answer": "no"}],
 "unanswered": {"questions": 4, "first": {"who": "User::bob", "action": "update", "what": "Post::shared", "why": "name the fields ..."}}}
```

The command exits with 0 whether answers differ or not. With `-fail-on-yes` it prints the
same and exits with 1 if anybody may do something new, so that a build stops: if a no
became a yes, or if the new rules say yes where the old ones have no answer, also about a
new action. It needs no server and changes nothing.

## Entities

Callers send references, not Cedar. The engine loads each entity through a
`Loader`, which in production reads the commit log: `flyerbase-rules -nats URL
-project shop -env prod -entities Event=events,Approval=approvals` (the env chart
sets them, the pairs from `data.types`; a sharded database also needs `-shards`).
Without `-entities` nothing loads, so rules about related documents, such as an
approval's event, deny.

A document that a rule looks up is as it was committed last. The engine asks the
leader of the log's stream and not the projection, which follows the log and can be
behind. So a role that you take away is gone for the next request, and a child can be
created right after its parent. If the log doesn't answer within 1.5 seconds, nothing
is decided: the rules service answers 503, and so do the Data API and the listeners
that asked it. It never falls back to older data.

The engine then
shapes the raw document with the schema: a string becomes an entity reference
where the schema says `User`, an RFC 3339 string becomes a `datetime`, and fields
the schema doesn't declare are dropped. It follows references breadth first, up
to `MaxDepth` (default 3). For example, `Task` leads to `Project`, which leads to
its owner. A `ParentSource` adds parents from OpenFGA (#15).

A caller can pass `properties` to supply an entity directly. The Data API does
this for the proposed document on a create.

`context.now` is always set by the engine. If the caller sends a value in the
context, it is replaced. A service that enforces the rules can send a time of its
own as `at`, beside the context. Only the Data API does so, and only for writes
under rules imported from Firestore, whose `request.time` is the time of the write.

A missing entity makes the rules that touch it fail to apply, so the default is
deny.

Actions and their groups come from the schema. With `action write;` and
`action update in [write] ...`, a policy on `action in Action::"write"` is about
`update` too, also through a group that is in another group.

## Task queues

The Data API asks before each enqueue (`POST /v1/queues/{queue}/tasks`,
[functions](functions.md#task-queues)) with action `enqueue` on
`TaskQueue::"{queue}"`. A ruleset that leaves them out of its schema denies
every enqueue (403). To open queues, declare them and permit callers:

```cedar
// schema
entity TaskQueue;
action enqueue appliesTo {
  principal: [User, Workload],
  resource: [TaskQueue],
  context: RequestContext,
};

// policy: services enqueue anywhere, verified users only to "emails"
permit (principal is Workload, action == Action::"enqueue", resource);
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::"emails")
when { principal.emailVerified };
```

## Jobs

The Data API asks before each call to a [job](jobs.md)'s runs with action `startRun`,
`readRun` or `cancelRun` on `BatchJob::"{job}"`. A ruleset that leaves them out of its
schema denies all of them (403). To open jobs, declare them and permit callers:

```cedar
// schema
entity BatchJob;
action startRun, readRun, cancelRun appliesTo {
  principal: [User, Workload],
  resource: [BatchJob],
  context: RequestContext,
};

// policy: the function "exports" does all with one job, admins may stop any
permit (principal == Workload::"exports", action, resource == BatchJob::"export");
permit (principal is User, action in [Action::"readRun", Action::"cancelRun"], resource is BatchJob)
when { principal.roles.contains("admin") };
```

## Topics

The Data API asks before each publish (`POST /v1/topics/{topic}/messages`,
[functions](functions.md#topics)) with action `publish` on `EventTopic::"{topic}"`. (`Topic` is a topic for
[push messages](messaging.md).) A ruleset that leaves them out of its schema denies every publish (403). To open
topics, declare them and permit callers:

```cedar
// schema
entity EventTopic;
action publish appliesTo {
  principal: [User, Workload],
  resource: [EventTopic],
  context: RequestContext,
};

// policy: services publish anywhere, users only to "feedback"
permit (principal is Workload, action == Action::"publish", resource);
permit (principal is User, action == Action::"publish", resource == EventTopic::"feedback");
```

Subscribing isn't a matter of the rules: whoever may deploy a Function chooses its trigger.

## Agents

The Data and Storage APIs fill in the principal from the verified token
(`internal/caller`). An agent becomes an `Agent` entity with `roles`,
`scopes` (its delegated scope), `hops` (how many agents deep the chain is),
`revision` and, when it acts for someone, `onBehalfOf`. A ruleset that
mentions agents declares those attributes; undeclared ones are dropped.
Agent requests also get `context.hops` and `context.onBehalfOf`.

Authority only narrows ([agents spec, section 5](architecture/agents.md#5-authorization-for-agents)).
When an agent acts on behalf of a user, `caller.Decide` evaluates the request
twice: once with the agent as principal, which applies its own grant and
scope, and once with the user (from the token's `obo` and `obo_roles`) as
principal. Both must allow. Agent rules can therefore only take authority
away from what the user has. An agent acting as itself (no `obo`) is
evaluated once, under its own grant.

Entities named in context, such as `context.approval`, are loaded like any
other entity, so a made-up id loads nothing.

Cedar skips a policy that fails to evaluate. For a `permit` that fails
closed; for a `forbid` it would fail open, so the engine denies when a
`forbid` errors and names it as the reason.

The flyer triage demo's ruleset in
[`examples/flyer-triage/rules`](../examples/flyer-triage/rules/) is the
worked example, with tests that prove the narrowing.

## Relationships: OpenFGA

Questions about sharing and membership go to OpenFGA. Examples: is this user in
a team that can edit this folder? Which teams does this user belong to,
including nested teams? Code lives in [`internal/relations`](../internal/relations).

- The model is [`deploy/openfga/model.json`](../deploy/openfga/model.json),
  with a readable copy in `model.fga`. Its types are users, teams (which can
  nest), and folders with owner, editor and viewer relations inherited from
  parent folders.
- Tuples are written **through the log**, as `relationship.v1.written` and
  `relationship.v1.deleted` events on `fb.{project}.{env}.rel.{type}.{id}`. An
  `Applier` copies them into OpenFGA in log order. Writes ignore duplicates and
  deletes ignore missing tuples, so replaying the log into a fresh store gives
  the same state.
- `relations.ParentSource` lets the rules engine see relationships as Cedar
  parents. With the edge `User -member-> team as Team`,
  `principal in Team::"eng"` is true for every member of `team:eng`, including
  members of nested teams.

## Plans: rules as query filters

`/access/v1/plan` partially evaluates every policy with the resource unknown,
fixes the resource type, and simplifies the result. It returns one of three
outcomes:

- `allow`: every resource of the type is allowed. An admin listing posts gets this.
- `deny`: reject the query. A page size over the cap gets this.
- `conditional`: one or more residual policies. The Data API turns the `permit`
  residuals into an `OR` filter and the `forbid` residuals into `AND NOT`
  conditions.

```text
@id("list-published")  permit (principal, action, resource) when { resource.published };
@id("owner-only")      permit (principal, action, resource) when { resource.owner == User::"alice" };
```

Each residual also carries a `filter`: the same condition over document fields,
in a store-neutral JSON tree (`and`, `or`, `not`, `const`, or a `field`, `op` and
`value`). Entity references become their id, so `resource.owner == User::"alice"`
becomes `{"field":"owner","op":"==","value":"alice"}`, and
`resource.readers.contains(principal)` becomes an `array-contains`. The request
may name the resource's `parents` (the Data API sends `Collection::"posts"`), so
`resource in Collection::"posts"` scopes are decided during planning.

Some residuals cannot be filters. They come back with `untranslatable` and a
reason instead:

- reading another entity's attributes, such as `resource.project.editors`, which
  is a cross-document lookup;
- comparisons on `datetime`, `decimal` and other extension types, which documents
  store as strings whose order is not the value's order;
- scopes on specific resources, and expressions that are not attribute tests;
- reading a context entry that the request names in `unknown`, such as
  `lookups.r0`, because its value depends on the resource.

Entities named in the context are loaded for a plan, as they are for a decision.

A `permit` of which only one side of an `||` cannot be a filter comes back with
the filter for the other side, and `narrowed` says what is missing.

The request's `context` may name entities, such as a document that a rule looks up.
They are loaded, as for one decision. A value of the context that follows from the
document is unknown for a plan: the request lists it under `unknown`, with the field
that it is the encoding of or why it can't be known, so that a rule which reads it
isn't decided as if it were missing. The Data API does so for
[imported rulesets](rules-firestore.md).

The Data API leaves out a `permit`, or a side of one, that it cannot translate (that
only narrows the results) and lists it in the reply's `omittedRules`. A `forbid` it cannot
translate rejects the query, since leaving it out would widen the results. See
[Queries](data-api.md#queries).

Partial evaluation is experimental in cedar-go (`x/exp`). Plans only build
filters. They never replace a decision: the Data API still checks each result.

## Shared collections

A project environment can share a top-level collection read-only with other
project environments ([ADR-0019](adr/0019-cross-project-sharing.md)). Start
`flyerbase-rules` with `-shares FILE`, the same file the Data API reads, and
two things are added to the ruleset when it loads:

- **The `SharedPrincipal` entity type**, with `project`, `env` and `kind`
  attributes. It is added as a principal of the `get` and `list` actions. A
  grantee's caller reaches the rules as this type, with the id
  `{project}/{env}/{kind}/{sub}` and no roles.
- **One permit per share**, with the id `share:{name}`:

  ```cedar
  @id("share:posts-for-shop")
  permit (
    principal is SharedPrincipal,
    action in [Action::"get", Action::"list"],
    resource is Post in Collection::"posts"
  )
  when {
    ((principal.project == "shop" && principal.env == "prod")) &&
    ["user"].contains(principal.kind) &&
    (resource.published == true)
  };
  ```

  The last line is the share's `when`. A share with `when` needs the
  collection's entity type in `type`. A share with `expires` also tests
  `context.now`.

How these combine with your ruleset:

- **Validation.** The generated permits are validated in strict mode with
  your policies. A `when` that names a field that can't exist fails the load,
  and the live ruleset keeps serving.
- **Forbids.** Your forbids apply to shared callers as they do to everyone.
- **Unconstrained permits.** A permit whose `principal` is unconstrained,
  such as a public read, admits shared callers just as it admits guests.
- **Revisions.** The shares are part of the revision. Removing a share, or
  deleting the file, is a new revision, and the realtime gateway resyncs its
  views when the revision changes.

## Decision log

When it is connected to NATS, every decision is published as a
`dev.flyerbase.decision.v1.made` CloudEvent. The event carries the decision id,
the ruleset revision and the reasons. It records references, not attribute
values, so the log does not become a second copy of user data. Publishing is
asynchronous, so the log adds no latency to a decision.

While NATS is down, decisions are made as before and at the same speed. The
service keeps thousands of them for when NATS is back. Those that it has no room
for are missing from the decision log, and its own log says how many, at most
every 10 seconds.

## Shadow and canary rulesets

A candidate ruleset can run next to the live one before it is released
(spec section 8, rules lifecycle):

- **Shadow.** Live enforces. The candidate is evaluated on the same request,
  and when the two disagree a `dev.flyerbase.decision.v1.diverged` event is
  published with both revisions, decisions and reasons.
- **Canary.** The candidate enforces for a sticky cohort of subjects (a
  hash of `Type::id`, see `rollout.Traffic.Pick`), live for everyone else. The
  side that did not enforce is still evaluated in shadow.
- **Promote and roll back** move the live pointer. Both are instant.

The rollout engine ([rollouts](rollouts.md)) drives this through
`rules.Router` for kind `ruleset`. The counter
`flyerbase_rules_shadow_evaluations_total{candidate, diverged}` gives a
divergence-rate check. For manual use, `flyerbase-rules -candidate-rules DIR
-candidate-weight N` stages a candidate at start; `/healthz` shows it.

Plans (query filters) always use the live ruleset.

### Replay diff

Before a candidate sees any traffic, replay recorded requests against both
rulesets and read the semantic diff:

```sh
flyerbase-rules diff -live rules/ -candidate rules-next/ \
  -requests decisions.jsonl -entities entities.json -fail-on-change
```

`-requests` takes JSON lines of requests or exported `decision.v1.made`
events. `-entities` is a JSON array of `{type, id, properties, parents}`. The
Markdown report (counts, flips by action and by policy, and each flipped
request) is meant for a pull request comment; `-json` prints the raw report.

On pull requests, the `rules-diff` workflow does this for every changed
ruleset that has `replay/requests.jsonl` (and optionally
`replay/entities.json`) next to its policies, compares against the base
branch, and posts or updates one comment. The label
`rules: no decision changes` turns any flip into a failed check.
`examples/flyer-triage/rules/replay` is a working example; run it locally
with `hack/rules-diff.sh origin/main`.

## Performance

`BenchmarkEvaluate` measures a cross-document rule (Task to Project) with three
entities loaded from memory. On a 4 vCPU VM it takes 17 µs. Real latency is
dominated by the documents that rules look up. `BenchmarkLoad` in `internal/ruledata`
measures one lookup with NATS and Postgres on the same machine: 0.14 ms from the commit
log, and 0.05 ms from the projection, where rules read before. In a cluster, add one
round trip to the stream's leader for each document looked up. A page of query results
is decided at once, in four calls at most for 1000 small documents, and a document that
several of its rules need is read once per call.

That holds for [imported rules](rules-firestore.md) too. `BenchmarkPageUnderImportedRules`
in `internal/dataapi` measures one page there, with the engine behind HTTP on the same 4 vCPU
VM, for rules with no, one and three `get()`:

| Documents | None, p50 (p99) | One | Three |
| --- | --- | --- | --- |
| 20 | 1.1 ms (2.4) | 1.3 ms (2.5) | 2.0 ms (3.6) |
| 100 | 4.3 ms (5.5) | 5.0 ms (6.2) | 6.4 ms (8.3) |
| 1000 | 37 ms (48) | 45 ms (54) | 56 ms (71) |

### Watch live policy decisions

`flyerbase rules watch` streams live `decision.v1.made` events over NATS from
`fb.{project}.{env}.decisions` without replaying history or creating a JetStream
consumer:

```sh
flyerbase rules watch -env prod
flyerbase rules watch -env prod -no -who User::bob -action update -on Post::news -limit 10 -for 2m
```

Each line prints the UTC time, `yes` or `no`, subject, action, resource, all
deciding policy names (or `no policy allows it` for an implicit refusal), and
any policy errors. Pass `-json` for one JSON object per line including `time`,
`rulesetRevision`, and `context`.
