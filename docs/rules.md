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
rules is an atomic pointer swap. Signed OCI bundles and staged rollout are
phase 3 (#24).

## API

The API follows the OpenID AuthZEN Authorization API 1.0.

| Endpoint | Purpose |
|---|---|
| `POST /access/v1/evaluation` | One decision |
| `POST /access/v1/evaluations` | A batch of decisions, answered in order |
| `POST /access/v1/plan` | Flyerbase extension: which resources of a type are allowed, for queries |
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

## Entities

Callers send references, not Cedar. The engine loads each entity through a
`Loader`, which in production reads the projection at a known sequence. It then
shapes the raw document with the schema: a string becomes an entity reference
where the schema says `User`, an RFC 3339 string becomes a `datetime`, and fields
the schema doesn't declare are dropped. It follows references breadth first, up
to `MaxDepth` (default 3). For example, `Task` leads to `Project`, which leads to
its owner. A `ParentSource` adds parents from OpenFGA (#15).

A caller can pass `properties` to supply an entity directly. The Data API does
this for the proposed document on a create.

`context.now` is always set by the engine. If the caller sends a value, it is
replaced.

A missing entity makes the rules that touch it fail to apply, so the default is
deny.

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

Partial evaluation is experimental in cedar-go (`x/exp`). Plans only build
filters. They never replace a decision.

## Decision log

When it is connected to NATS, every decision is published as a
`dev.flyerbase.decision.v1.made` CloudEvent. The event carries the decision id,
the ruleset revision and the reasons. It records references, not attribute
values, so the log does not become a second copy of user data. Publishing is
asynchronous, so the log adds no latency to a decision.

## Performance

`BenchmarkEvaluate` measures a cross-document rule (Task to Project) with three
entities loaded from memory. On a 4 vCPU VM it takes 17 µs. Real latency will be
dominated by the projection loader.
