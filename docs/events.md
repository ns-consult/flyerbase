# Events

Every state change in Flyerbase is an event appended to the commit log. Triggers,
realtime listeners, projections and audit all read the same events. Go code uses
[`internal/event`](../internal/event). The JSON Schema is
[`schemas/event-v1.schema.json`](schemas/event-v1.schema.json).

## Envelope

The envelope is CloudEvents 1.0 in structured JSON mode. See the example in
[`internal/event/testdata`](../internal/event/testdata).

| Attribute | Required | Meaning |
|---|---|---|
| `specversion`, `id`, `source`, `type`, `time` | yes | CloudEvents core. `id` is a ULID and is also the JetStream de-duplication key. `type` starts with `dev.flyerbase.` and carries a version, as in `document.v1.updated`. |
| `subject` | usually | What the event is about, for example `documents/posts/p123`. |
| `sequence` | after commit | Position in the commit log. For document events it is also the document's version. |
| `partitionkey` | no | The ordering key, for example the document path. |
| `traceparent`, `tracestate` | no | W3C trace context, continued into every consumer. |
| `authtype` | yes | `user`, `anonymous`, `unauthenticated`, `workload`, `agent`, `operator` or `system`. |
| `authid` | for identified principals | The user id, workload name or agent name. |
| `rulesetrevision` | for authorized writes | Which ruleset allowed the change. |
| `correlationid` | yes | Shared by everything one request caused. A new chain uses its own `id`. |
| `causationid` | when `hops` > 0 | The `id` of the event that directly caused this one. |
| `hops` | yes | How far this event is from the start of the chain. Delivery stops above 16. |
| `transactionid`, `transactionsize` | batches and transactions | Every event of an atomic batch carries the batch's id and its number of events. The log gives them consecutive sequences, and the projection applies them in one database transaction. [Which documents they changed](data-api.md#what-was-written-together) can be asked for. |
| `sensitivity` | no | `public`, `internal`, `confidential` or `restricted`. It never drops along a chain. |
| `onbehalfof` | agent events | The user an agent is acting for. |
| `agentrevision` | agent events | The exact agent revision (prompt, model, tools) that acted. |
| `functionrevision` | function writes | The function revision (Knative revision) that wrote the event, taken from its workload token, never from the request. [`flyerbase repair`](repair.md) finds a bad revision's writes by it. |
| `operator` | changes made with an environment's own keys | Who ran the [command](security-controls.md#record-of-administrative-actions), as their machine says. Not checked: whoever has the keys can write any name. |
| `imported` | `userCreated` of an account from elsewhere | `true` if the user had their account at another identity provider before and kept its uid: [an import](auth-api.md#importing-users), or the first sign-in with [`preserveSubject`](auth-api.md#keeping-upstream-uids). Such users start no [function for new users](functions.md#users). |
| `approvalid` | no | The human approval that allowed this action. |
| `purpose` | no | Why the actor did this, used by rules and audit. |
| `taint` | no | Comma-separated labels for untrusted input, such as `untrusted-image`. Taint propagates along a chain. |

CloudEvents extension values cannot be lists, so `taint` is comma separated.

## Rules enforced by `Validate`

- An `agent` event must have an `agentrevision`. `onbehalfof` and `agentrevision`
  are only allowed on agent events.
- `functionrevision` is only allowed on `workload` events, and `operator` only on
  `operator` and `system` events.
- An event with `hops` greater than 0 must have a `causationid`.
- `traceparent` must be W3C version 00, with a trace id and span id that are not
  all zeros.
- `data` must be valid JSON.

## Schemas

The envelope is described by
[`schemas/event-v1.schema.json`](schemas/event-v1.schema.json), and the `data`
of each event type by a JSON Schema in [`schemas/events/`](schemas/events/index.json).
`event.New` sets `dataschema` to the type's schema URI when it has one.

- The document, storage, identity, relationship, rules decision
  (`decision.v1.made`, `.diverged`), schedule, task, config, hosting,
  approval (`approval.v1.requested`, `.granted`, `.denied`), messaging, agent
  (`agent.v1.step`, `.shadowStep`, `.sessionEnded`), tool, model usage,
  budget, swarm and rollout (`rollout.v1.progressed`, `revision.v1.promoted`,
  `.rolledBack`) families have schemas: every event Flyerbase writes to a log.
  `function.v1.dryrun` is a function's answer to the
  dispatcher, not a log event: its data schema is in
  [`schemas/answers/`](schemas/answers/function.v1.dryrun.schema.json) and the
  [function conformance kit](functions.md#conformance) checks it.
- An approval event is a created approval document retyped by its
  `decision` field (`dataapi.ApprovalEvents`), so its `dataschema` is the
  approval schema, not the document one.
- An event without `data` is checked as `null`, so a schema says whether
  `data` may be left out (`task.v1.dispatched` carries the caller's payload,
  any JSON or none).
- Each type with a schema has a golden event in `internal/event/testdata`, kept
  forever: a change to a schema inside one version must still accept every
  golden event, so only additive, optional fields can be added. Anything else
  is a new version of the type (`document.v2.updated`).
- Tests check what they emit with `eventtest`: the Data API, Auth API,
  relationship, config, hosting, task, schedule, messaging and agent tests
  validate every event on their streams at cleanup (`eventtest.CheckStream`;
  fired schedules as the dispatcher stamps them), and the Storage, decision
  log and rollout tests every event they publish.
- Schemas are checked in CI and tests only. The platform does not validate
  its own events at runtime.

### Consumers

A Function or Agent can declare what it reads under `spec.reads`: event
types (with or without the `dev.flyerbase.` prefix) and dotted paths into
their data, with `*` for array items.

```yaml
reads:
  - type: approval.v1.granted
    fields: [new.decision, new.event]
```

`flyerbase schema consumers <file|dir>...` checks every declaration
(`schemas.CheckReads`): the type must have a schema, and each field must be
one the schema allows. A document's fields are free-form, so `new.status`
passes; a property that an `additionalProperties: false` object doesn't
list fails. CI runs it over `examples/`, `deploy/` and `hack/e2e/`. The
flyer publisher declares its reads.

The same check runs where the declarations are used:

- The Function controller sets a `ReadsValid` condition. While it is false
  the Function is not Ready (reason `InvalidReads`) and its Knative Service
  is left as it was, so the revision already running keeps serving.
- The agent runtime refuses a manifest whose reads don't match
  (`Agent.Validate`), the stable revision's or a rollout candidate's, so a
  candidate whose inputs are not served never starts.

### Evolving a schema

Inside a version a schema may only gain optional properties and change its
documentation (`title`, `description`, `$comment`, `examples`). Everything
else is breaking and needs a new version of the type: removing a type or a
property, a new `required` field, and any change to `type`, `enum`, `const`,
bounds, `pattern`, `format`, `additionalProperties` or a `oneOf` branch.
Widening counts too (a new enum value, `null` allowed), because a consumer
written against v1 may rely on what a field can hold.

CI enforces this on every pull request with

```sh
flyerbase schema diff -old-goldens base/internal/event/testdata -new-goldens internal/event/testdata \
  base/docs/schemas docs/schemas
```

against the base branch (`schemas.Diff`). The same run replays the base's
golden events: each must still exist byte for byte and validate against the
new schemas (`schemas.CheckGoldens`). Add a golden for a new field rather
than editing an old one.

A consumer that validates events itself should accept unknown properties:
a schema with `additionalProperties: false` can still gain optional ones.

### AsyncAPI

[`docs/schemas/asyncapi/events.asyncapi.json`](schemas/asyncapi/events.asyncapi.json)
is an AsyncAPI 3.1 document of every event Flyerbase itself publishes: one
channel per subject family (address, stream, parameters), one message per
event type, and as payload the structured CloudEvent with `type`,
`dataschema` and `data` pinned to the files above. Use it to generate
consumers or browse the events in AsyncAPI tools.

It is generated from the channel table in
[`docs/schemas/channels.go`](schemas/channels.go) and `events/index.json`.
After changing either, run

```sh
go test ./docs/schemas -run TestAsyncAPI -update
```

The test fails while the file is out of date, or while a type with a schema is
on no channel. The table is checked against real traffic too:
`eventtest.CheckStream` fails a test whose events are on a subject that no
channel of their type matches (`schemas.CheckSubject`). A channel's last
parameter may span several tokens (`x-flyerbase-tokens`), as a document path
does. User topics (`fb.{project}.{env}.topic.{name}`) carry the app's own
events and are not in the document.

## Making events

```go
root, _ := event.New(event.ObjectFinalized, "objects/flyers/f1.jpg",
    event.Origin{Source: src, AuthType: event.AuthUser, AuthID: "alice"}, data)

// The extractor agent reacts. Correlation, causation, hops, trace,
// sensitivity and taint are all carried over.
next, err := event.CausedBy(root, event.DocumentCreated, "documents/events/e42",
    event.Origin{Source: src, AuthType: event.AuthAgent, AuthID: "flyer-extractor",
        OnBehalfOf: "alice", AgentRevision: "flyer-extractor-r3"}, doc)
// err wraps event.ErrTooDeep once a chain passes MaxHops.
```

## Event types

| Family | Types |
|---|---|
| Documents | `document.v1.created`, `.updated`, `.deleted`, `.erased` |
| Storage | `object.v1.finalized`, `.deleted` |
| Identity | `auth.v1.userCreated`, `.userLinked`, `.userUpdated`, `.userDeleted`, `.userSignedIn`, `.identityLinked`, `.agentsUpdated` |
| Relationships | `relationship.v1.written`, `.deleted` |
| Rules | `decision.v1.diverged` |
| Agents | `agent.v1.step`, `.shadowStep`, `.sessionEnded`, `tool.v1.called`, `.returned` |
| Models and budgets | `model.v1.usage`, `model.v1.embedded`, `budget.v1.exhausted` |
| Swarms | `swarm.v1.loopDetected`, `swarm.v1.budgetExhausted`, `swarm.v1.taskBudgetExhausted`, `swarm.v1.runRefused` |
| Approvals | `approval.v1.requested`, `.granted`, `.denied` |
| Schedules | `schedule.v1.fired` |
| Tasks | `task.v1.dispatched` |
| Topics | `topic.v1.published` |
| Jobs | `job.v1.finished` |
| Config | `config.v1.updated` |
| Hosting | `hosting.v1.released`, `hosting.v1.removed` |
| Messaging | `messaging.v1.tokenRegistered`, `messaging.v1.tokenUnregistered`, `messaging.v1.subscribed`, `messaging.v1.unsubscribed`, `messaging.v1.sendRequested`, `messaging.v1.delivered`, `messaging.v1.failed`, `messaging.v1.progressed` |

All types are prefixed with `dev.flyerbase.`.

`document.v1.erased` removes a document for erasure
([ADR-0014](adr/0014-erasure.md)). Its data is empty, not even the last
fields, and the projection, realtime, the vectors index and `Log.Current`
treat it as a delete; the path can be created again. Only operators and the
erasure job write it (`dataapi.API.Erase`), without asking the rules. A
Function sees it only if its document trigger lists `erased` in `events`
(or lists none); use that to drop data derived from the document.

## Subjects, streams and accounts

Built by [`internal/subject`](../internal/subject).

```text
fb.{project}.{env}.db.{database}.doc.{collection}.{docId}[.{collection}.{docId}...]
fb.{project}.{env}.bucket.{bucket}.obj.{segment}[.{segment}...]
fb.{project}.{env}.auth.user.{uid}
fb.{project}.{env}.topic.{name}
```

- Project, environment, database and bucket names are lowercase letters, digits
  and dashes.
- Every path segment becomes one token. Letters, digits, `-` and `_` pass through
  unchanged. Every other byte, `~` included, becomes `~XX` in hex, so
  `alice@example.com` becomes `alice~40example~2Ecom`. The mapping is reversible
  and never changes.
- Path patterns compile to subject filters. `posts/{id}` becomes `...doc.posts.*`,
  `posts/{id}/comments/{cid}` becomes `...doc.posts.*.comments.*`, and
  `posts/{rest=**}` becomes `...doc.posts.>`. For
  [patterns that a filter can't say](functions.md#triggers) the dispatcher checks the path too.
- Object names are split into one token per segment, not encoded as a single
  token as the spec first said. That lets a storage trigger on `flyers/**` be the
  filter `...obj.flyers.>`.
- Each database has one stream, which is its commit log: `FB_{PROJECT}_{ENV}_DB_{DATABASE}`.
  Each other family gets one stream per project environment:
  `FB_{PROJECT}_{ENV}_{FAMILY}`.
- On a cluster shared between teams, each project environment is one NATS
  account, `fb-{project}-{env}`, and its services sign in to it with an nkey
  (chart value `nats.nkeySecret`, CLI variable `FLYERBASE_NATS_NKEY_FILE`).
  Accounts can't see each other's streams or subjects
  ([ADR-0022](adr/0022-shared-cluster-isolation.md)). Without accounts, every
  env on the cluster shares one, and only one team should use it.
