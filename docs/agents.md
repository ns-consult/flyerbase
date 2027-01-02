# Agents

An agent is an event consumer with an identity
([agents spec](architecture/agents.md)). This page covers what is built:
the `Agent` and `Model` resources, the runtime, the model gateway and how an
agent gets its authority. The flyer triage demo in
[`examples/flyer-triage`](../examples/flyer-triage/) uses all of it.

## Resources

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Agent
metadata: { name: flyer-extractor }
spec:
  model: { ref: vision }                  # a Model, never a provider
  prompt: { file: prompt.md }             # part of the revision
  triggers:
    - type: dev.flyerbase.object.v1.finalized
      subject: buckets/uploads/objects/flyers/**
  input: { attachObject: true }           # send the uploaded image to the model
  tools:                                  # everything else is denied
    - platform: data.create
      collections: [events]
  delegation: { mode: onBehalfOf, maxHops: 3 }
  budget: { turns: 4, toolCallsPerSession: 4 }
---
apiVersion: flyerbase.dev/v1alpha1
kind: Model
metadata: { name: vision }
spec: { provider: anthropic, model: claude-opus-5-5, maxTokens: 4000, effort: medium }
```

Go types and loaders are in [`api/v1alpha1`](../api/v1alpha1/agent_types.go).
An agent's **revision** is a hash of its whole spec, prompt text included
(`flyerbase-agent revision agent.yaml` prints it), so a new prompt is a new
revision. Every event the agent causes carries it as `agentrevision`.

Platform tools: `data.get`, `data.query` (the [Query API](data-api.md)),
`data.search` ([semantic memory](#semantic-memory)), `data.create` and
`data.update`. A grant can limit a tool to `collections`
and, for `data.update`, to `fields`. Programs can register custom tools by
name beside these.

### MCP tools

A grant can name one tool of a remote [MCP](https://modelcontextprotocol.io/)
server, reached over streamable HTTP:

```yaml
  tools:
    - mcp: { server: https://crm.internal/mcp, tool: lookup_customer }
    - mcp: { server: https://crm.internal/mcp, tool: add_note, name: crm_note }
```

At start the runtime opens one session per server, takes each granted tool's
description and input schema from the server's `tools/list`, and refuses to
start if a granted tool is missing. The model calls it as `name` (default
`mcp_{tool}`). Calls are bracketed by `tool.v1.called` and `tool.v1.returned`
like every tool. The answer is the result's structured content, or else its
text; an error result goes back to the model as an error. A session the server
dropped is reopened once on the next call.

A tool counts as a write unless the server marks it `readOnlyHint`, so shadow
revisions and replays do not call it.

**Tool proxy.** [`flyerbase-tools`](../cmd/flyerbase-tools) is the egress point
for MCP calls. `POST /v1/tools/list {server}` and
`POST /v1/tools/call {server, tool, arguments}` take the caller's bearer token,
reach only the servers in `-servers`, and ask the rules engine before every
call: action `callTool` on `Tool::"{server}#{tool}"`, with attributes
`server`, `name` and `readOnly`. An agent acting for a person is evaluated as
the agent and as the person, as everywhere ([rules](rules.md#agents)). A
denied call never reaches the server. A ruleset that allows agents read-only
CRM tools:

```cedar
permit (principal is Agent, action == Action::"callTool", resource is Tool)
when { principal.scopes.contains("crm:read") && resource.readOnly };
```

`readOnly` is what the MCP server says about its own tool (`readOnlyHint`),
read once from its `tools/list`. The proxy doesn't check it. Base a permit on it
only for servers you trust to label their tools honestly, and name tools for
any other server:

```cedar
permit (principal is Agent, action == Action::"callTool", resource is Tool)
when { principal.scopes.contains("crm:read") &&
       resource.server == "crm" && ["search", "get_contact"].contains(resource.name) };
```

Start `flyerbase-agent` with `-tools-url http://flyerbase-tools` to send MCP
traffic through the proxy. It lists tools with the agent's own token and makes
each call with the session's token, so the rules see the agent and the person it
acts for. A denied call goes back to the model as an error result with the
reason. Without `-tools-url` the runtime connects to the servers directly and no
rules decision is made.

In the Helm chart, set `tools.enabled` and list the MCP endpoints in
`tools.servers`. The chart then runs `flyerbase-tools`, starts every agent with
`-tools-url=http://flyerbase-tools:8080`, and adds the NetworkPolicy
`flyerbase-agents-egress`: agent pods may open connections inside the cluster
and to DNS only, so an MCP server outside the cluster is reachable only through
the proxy. If the agents reach something else outside the cluster, such as the
Auth API by its public URL, add egress rules for it in `tools.extraAgentEgress`,
or turn the policy off with `tools.restrictAgentEgress: false`. The policy needs
a network plugin that enforces NetworkPolicy.

**Platform tools over MCP.** An agent that is not built on the Flyerbase
runtime, such as one written with another framework, can use the platform data
tools as an MCP server. `flyerbase-tools -data http://flyerbase-data:8080`
serves them at `/mcp` over streamable HTTP; the chart always sets `-data`, so
inside the cluster the endpoint is `http://flyerbase-tools:8080/mcp`.

| Tool | Read-only | Data API call |
| --- | --- | --- |
| `data_get {path}` | yes | `GET /v1/documents/{path}?consistency=strong` |
| `data_query {collection, where, orderBy, limit}` | yes | `POST /v1/query` with `"consistency": "strong"` |
| `data_search {collection, text, limit}` | yes | `POST /v1/search` |
| `data_aggregate {collection, where?, count?, sum?, average?}` | yes | `POST /v1/aggregate` with `"consistency": "strong"` |
| `data_create {collection, id?, data, types?}` | no | `POST /v1/documents/{collection}/{id}`, with `types` `POST /v1/batch` |
| `data_update {path, fields, types?}` | no | `PATCH /v1/documents/{path}?updateMask=...`, with `types` `POST /v1/batch` |

Each call goes to the Data API with the MCP request's own `Authorization`
header and cause headers (`Ce-Causationid` and the rest), so the Data API's
rules decide it exactly as they decide any other request from that caller. A
refused call comes back as an error result with the status and the reason.
`data_create` without an `id` picks a random one; send the same `id` when you
retry, so the document is written once. `types` names the values that are not
plain JSON, such as `{"startsAt": "timestamp"}` ([value types](data-api.md#batches-and-transactions)):
without it a time is stored as plain text. A time may have any zone; it is stored in UTC.
The runtime's `data.create` and `data.update` take it too. `data_get`, `data_query`, and `data_aggregate`, like the
runtime's `data.get` and `data.query` tools, read strongly ([consistency](consistency.md)): an agent is usually handed a document
by an event or by another agent's write a moment ago, and an eventual read
could miss it while the projection catches up. Unlike `spec.tools` grants, these tools
are not narrowed to collections or fields; the rules are the only limit.

### Running code

Agents can run programs they write with the `run_code` tool of
[`flyerbase-sandbox`](../cmd/flyerbase-sandbox) ([ADR-0012](adr/0012-agent-sandbox.md)).
It is an MCP server, so an Agent grants it like any other MCP tool:

```yaml
  tools:
    - mcp: { server: http://flyerbase-sandbox:8080/mcp, tool: run_code }
```

The model sends `{language, code, stdin?, files?, timeoutSeconds?}`, where
`language` is `python`, `javascript` or `bash`, and gets back
`{exitCode, stdout, stderr, truncated, timedOut, durationMs}`. A program that
fails is a normal result, so the model can read the traceback and try again.
Only refused input (an unknown language, code over 64 KiB, more than 16 files or
1 MiB of them, a file name outside the working directory, a timeout over the
broker's `-max-timeout`) and infrastructure failures are errors.

Every call starts from a clean pod and the pod is deleted afterwards: the broker
claims one from an Agent Sandbox `SandboxWarmPool` (a `SandboxClaim` per run),
sends the program to the executor in it, and deletes the claim. The pod runs
under gVisor (`runtimeClassName: gvisor`), as uid 65532, with a read-only root,
a 64 MiB in-memory work directory, no service account token, and a
NetworkPolicy with no egress at all, not even DNS. So the program cannot reach
platform data, the model gateway or the internet: pass it what it needs as
`stdin` or `files`, and write what it returns back with the data tools. Python
has only its standard library and there is no `pip`.

The tool is marked read-only, since nothing outside the discarded pod changes,
so shadow revisions and replays call it too.

**Who may run code.** Calls go through the tool proxy, so a ruleset must allow
action `callTool` on the broker's `run_code`. This one lets agents with the
`code:run` scope do it, in self mode or for a person with the `analyst` role
(both halves of the decision must allow, as for every agent):

```cedar
permit (principal is Agent, action == Action::"callTool", resource is Tool)
when {
  principal.scopes.contains("code:run") &&
  resource.server == "http://flyerbase-sandbox:8080/mcp" &&
  resource.name == "run_code"
};

permit (principal is User, action == Action::"callTool", resource is Tool)
when {
  principal.roles.contains("analyst") &&
  resource.server == "http://flyerbase-sandbox:8080/mcp" &&
  resource.name == "run_code"
};
```

**Deploying.** Set `sandbox.enabled` (with `tools.enabled`) in the Helm chart.
It runs the broker, adds it to the tool proxy's `-servers`, and creates the
`SandboxTemplate` and `SandboxWarmPool` (`sandbox.warmPool` ready pods, 2 by
default). The broker's NetworkPolicy admits only the tool proxy, because an
agent calling the broker directly would skip the rules decision. The cluster
needs the [Agent Sandbox](https://agent-sandbox.sigs.k8s.io/docs/) controller
and a `gvisor` RuntimeClass: `make dev-up` installs both on kind, and on GKE the
RuntimeClass comes with a GKE Sandbox node pool (`sandbox_pool` in
flyerbase-infra's `gke-cluster` module). `sandbox.runtimeClassName: ""` runs
the pods as ordinary containers, which is only a container boundary. For local
development without a cluster, `flyerbase-sandbox -executor URL` sends programs
to one `flyerbase-sandbox-exec`, which is not isolated at all.

Metrics: `flyerbase_sandbox_runs_total{language,outcome}` (outcome `ok`,
`exit_nonzero`, `timeout`, `invalid` or `error`) and
`flyerbase_sandbox_run_duration_seconds`, which includes claiming the pod.

### Approvals

A grant marked `risk: high` runs only under a person's approval of that call
([architecture, section 5](architecture/agents.md#5-authorization-for-agents)).
Any other non-empty `risk` is refused when the Agent loads.

```yaml
  triggers:
    - { type: dev.flyerbase.document.v1.created, subject: "documents/tickets/*" }
    - { type: dev.flyerbase.approval.v1.granted, subject: "documents/approvals/*" }
  tools:
    - mcp: { server: https://payments.internal/mcp, tool: refund }
      risk: high
```

An approval is a document in the approvals collection (`-approvals`, default
`approvals`), the same collection and events the flyer triage demo uses:

```json
{"decision": "granted", "approver": "carol", "agent": "support-triage",
 "tool": "mcp_refund", "input": {"order": "o-17", "amount": 40}}
```

`tool` is the name the model calls. `input` is optional: when set, the call must
use exactly that input (compared by value, so key order does not matter).

1. **Asking.** When the model calls a high-risk tool in a session that has no
   matching approval, the call is not made. The model gets an error saying a
   person must approve it and not to retry, and the runtime appends
   `approval.v1.requested` to the session with the agent, tool, input, call id
   and reason. An approvals UI can show these with an ordinary realtime
   listener. Shadow sessions and replays never ask.
2. **Approving.** An approver creates the approval document. Who may is up to
   the rules, as for flagged flyers (`approval-create` in
   [04-publish.cedar](../examples/flyer-triage/rules/04-publish.cedar)). The
   Data API commits it as `approval.v1.granted` with `approvalid` set to its
   id (`-approvals` on `flyerbase-data`).
3. **Running.** The agent's trigger on `approval.v1.granted` starts a new
   session whose trigger carries the approval id. Before the high-risk call
   the runtime reads `approvals/{id}` with the session's own credentials (so
   the agent needs a `get` rule on approvals) and checks that it is
   `granted`, for this agent, for this tool and, if it has one, for this
   input. A missing or unreadable approval approves nothing.

**In the rules too.** A checked high-risk MCP call carries `Ce-Approvalid` to
the tool proxy, which passes it to the rules as `context.approval`, an entity
loaded from the approvals collection (set `Approval=approvals` in
`flyerbase-rules -entities`). A made-up id loads nothing. So a project can also
hold the line in Cedar, for agents and people alike:

```cedar
// Refunds never run without a granted approval.
forbid (principal, action == Action::"callTool", resource is Tool)
when { resource.name == "refund" }
unless { context has approval && context.approval.decision == "granted" };
```

The `callTool` context in the schema then declares `approval?: Approval`, and
the `Approval` entity declares the fields the policies read (`decision`,
`agent`, `tool`; make fields such as the flyer demo's `event` optional when one
collection holds both kinds). Ordinary calls carry no approval, so projects
that do not use `risk: high` need no schema change.

## Runtime

`flyerbase-agent` serves binary-mode CloudEvents from the trigger
dispatcher ([ADR-0006](adr/0006-trigger-dispatcher.md)). One trigger is one
**session**, with the trigger's id as the session id.

1. Ignore events that match no trigger. Refuse triggers already
   `maxHops` deep (default 3) and record `swarm.v1.loopDetected`.
2. Read the session's committed steps from the log. A finished session
   answers at once; an interrupted one resumes after its last step.
3. Get credentials (below).
4. Each model turn is a **step**: call the model through the gateway, run
   the tool calls it asks for, then commit `agent.v1.step` with the turn's
   content and tool results. Tool calls are bracketed by `tool.v1.called`
   and `tool.v1.returned`.
5. End with `agent.v1.sessionEnded`: `done`, `budget`, `turns`, `loop`,
   `refused` (the model declined) or `denied` (the Auth API refused).

Everything goes to subject `fb.{p}.{e}.agent.{agent}.session.{id}` in stream
`FB_{P}_{E}_AGENTS`, caused by the trigger, so a session's history is a
subject and its lineage is the causation chain. Steps carry a deterministic
message id, so a retried step commits once. `data.create` derives the
document id from the session and the model's tool call id, so a retried
create finds its own document instead of writing a second one.

Content from the trigger is fenced and labeled as data. Authority never
comes from content: it comes only from the session's credentials, and
denials go back to the model as error results with the reason, so it can
correct itself.

**Shadow mode** runs a revision on the same events without effects: tools
that write (`data.create`, `data.update`, MCP tools not marked read-only) are
not called, and steps are recorded as `agent.v1.shadowStep`
for comparison with the live revision. `-shadow` runs a whole replica that
way; the rollout router below shadows one revision next to another.

HTTP status to the dispatcher: 2xx when the session ended (or the event was
skipped on purpose); 503 when the model, the log or the Auth API was
unavailable, so the dispatcher redelivers and the session resumes.

## Authority

| `delegation.mode` | Credentials | Rules see |
|---|---|---|
| `onBehalfOf` | [Event delegation](auth-api.md#event-delegation): an on-behalf-of token for whoever caused the trigger | The agent, then the user. Both must allow ([rules](rules.md#agents)). |
| `self` | The agent's own workload token | The agent alone, under its own grant |

Use `onBehalfOf` when the agent does something the person could do (the
extractor writes the uploader's event). Use `self` when the agent does what
the person must not do themselves (the checker sets an event's status).

The runtime proves who it is with a projected Kubernetes service account
token whose audience is the Auth API; it never holds a user's token.

## Model gateway

`flyerbase-modelgw` is the only egress from agents to model providers
(`POST /v1/complete`, provider-neutral JSON). It:

- resolves the Model name to a provider and model, so agents never name
  providers and provider keys exist only in the gateway's pod;
- accepts agent tokens only (embeddings also take workload tokens);
- enforces a token budget per agent session (chart `modelgw.defaultBudget`,
  or `modelgw.budgets` by agent), shared across replicas in a JetStream
  key-value bucket, and caps each answer at what is left;
- with `-correlation-budget` (chart `modelgw.correlationBudget`), also caps
  the tokens of every session caused by one event chain. The runtime sends the
  trigger's correlation id with each call, so agents that react to each other's
  results share one budget instead of each starting fresh. An answer is capped
  at what is left on the tighter of the two;
- with `-swarms` (chart `modelgw.swarms`), also caps every member of a
  [Swarm](#swarms) with a `budget.tokens` at the swarm's shared count for the
  current window, and records `swarm.v1.budgetExhausted` when it runs out;
- records `model.v1.usage` per call and `budget.v1.exhausted` when a session
  or a chain runs out (`scope` `session` or `correlation`), on `fb.{p}.{e}.agent.{agent}.usage`, so cost per step, session,
  agent and user is a query over events;
- counts every answered call's tokens in the metric
  `flyerbase_model_tokens_total`, by agent, model and type, so a dashboard or
  an alert can say what each agent spends without reading the events. A person's
  own agent counts under its client's name, without their user id;
- traces calls with the OpenTelemetry generative AI attribute names;
- finishes the calls in progress when it is told to stop, as in a rollout, for
  up to `-grace` (default 10m, chart `modelgw.graceSeconds`), since each may
  have cost its tokens already.

Providers:

| Provider | Calls | Credentials |
|---|---|---|
| `gemini` | Gemini through the official Go SDK (`google.golang.org/genai`) | Vertex AI with `-gemini-project` (or `GOOGLE_CLOUD_PROJECT`) and the pod's workload identity; otherwise the Gemini API with `GEMINI_API_KEY` |
| `anthropic` | The Claude Messages API through the official Go SDK | `ANTHROPIC_API_KEY` |
| `hash` | Embeddings only: deterministic hashed bag of words, for tests and offline demos | none |
| `fake` | A script, for tests | none |

The flyer triage demo's `vision` Model runs on `gemini-3.8-flash` for now;
`claude-opus-5-5` on `anthropic` is the other tested option, and switching
is a new Model revision. On GKE the gateway runs as the Kubernetes service
account `flyerbase-system/modelgw`, which flyerbase-infra grants
`roles/aiplatform.user`, so no key exists. Gemini returns thought
signatures with tool calls; the gateway keeps them on the step's parts
(`signature`) and sends them back on later turns, so a resumed session
works too.

The `live-model` workflow runs the extractor's golden set and the checker
against the real model when the agents or the gateway change. The
in-house gateway is deliberately small; decision A2 (Agent Router or
agentgateway) remains open and the HTTP contract is what would move.

**Embeddings.** `POST /v1/embed {model, input, task, session}` returns one
vector per input text (`{vectors, dimensions, model, usage}`), for the
semantic memory of [#227](https://github.com/ns-consult/flyerbase/issues/227).
`task` is `document` (default) for text that gets stored and `query` for text
that is searched with. Gemini tunes its vectors for each. A Model sets the
vector length with `dimensions`:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Model
metadata:
  name: embeddings
spec:
  provider: gemini
  model: gemini-embedding-001
  dimensions: 768
```

Agents and workloads may call it, such as the vector indexer, which runs as a
workload; users may not. A call takes 1 to 100 inputs of up to 32 KiB each.
An agent's call with a `session` counts its input tokens against that
session's budget. Every call records `model.v1.embedded` on the caller's
usage subject. The Gemini API reports no token counts for embeddings, so
there the gateway estimates four bytes a token.

## Semantic memory

Agents recall documents by meaning through a vector index built from the
commit log ([#227](https://github.com/ns-consult/flyerbase/issues/227)).
[`internal/vectors`](../internal/vectors) keeps it in Postgres with
[pgvector](https://github.com/pgvector/pgvector). A **Spec** names a top-level
collection, the fields whose text is embedded and the embedding Model:

```json
{"collection": "events", "fields": ["title", "venue.name", "tags"], "model": "embeddings", "dimensions": 768}
```

- The **Indexer** reads the collection's document events from the start of the
  log. It joins the fields into text: strings, numbers and lists of them, with
  dotted paths reaching into maps. It embeds the text through the model
  gateway's `POST /v1/embed` as a workload, and upserts one row per document
  behind a sequence guard, so a redelivered older event changes nothing.
- An update that leaves the embedded fields as they were is not embedded again.
- A delete, or a document with none of the fields, becomes a tombstone that
  search skips.
- Each Spec is its own generation: the table `fb_vectors_{id}` and the durable
  consumer `vectors-{id}`, where the id is a hash of the Spec. A new Model or a
  new field list builds a new index beside the old one, which keeps serving
  until it is switched.
- The table has an HNSW index for cosine distance. `Store.Nearest` returns the
  closest documents.

**Running it.** `flyerbase-data -vectors specs.json` reads a JSON list of Specs
and serves [search](data-api.md#search) from them: the first Spec listed for a collection
serves that collection. Add `-index-vectors` to also run one indexer per Spec.
Both embed through the model gateway as a workload, so they need these flags:

- `-modelgw`, the model gateway (default `http://flyerbase-modelgw:8080`);
- `-auth`, the Auth API, where it exchanges its projected service account token
  (`-sa-token`, audience `flyerbase-auth`) for its own workload token. With
  `-trust-payload-header` and no `-auth`, it sends unsigned workload claims
  instead, for local development.

Run `-index-vectors` in exactly one pod, because each generation has one
durable consumer; every Data API replica can serve search. The Helm chart does
that with `vectors.enabled`:

```yaml
modelgw:
  enabled: true      # with an embedding Model, such as the one above
postgres:
  imageName: ghcr.io/cloudnative-pg/postgresql:16-standard-bookworm
vectors:
  enabled: true
  specs:
    - {collection: events, fields: [title, venue.name], model: embeddings, dimensions: 768}
```

The chart runs the indexer as the Deployment `flyerbase-vectors`, and gives
`flyerbase-data` the same specs and identity for search. Both run as the
service account `flyerbase-vectors`. List `system:serviceaccount:{namespace}:flyerbase-vectors`
under `workloads` in the Auth API config. pgvector is not a trusted extension,
so the chart installs it with the cluster (`postInitApplicationSQL`). CloudNativePG's
`standard` images include it; its `minimal` ones do not. On a cluster created
before vectors were enabled, run `CREATE EXTENSION vector` once as the
superuser. CI's Postgres is `pgvector/pgvector:0.8.1-pg16`.

**Search.** The Data API's [`POST /v1/search`](data-api.md#search) embeds the
text with the index's Model (task `query`) and ranks the documents by cosine
distance. Each one then passes the `list` rule, so an agent acting for a user
recalls only what that user can read.

Agents search with the `data.search` platform tool, which a grant can limit to
`collections`, and agents outside the runtime with `data_search` over
[MCP](#mcp-tools). Apps call it with the web SDK's `collection(c).search(text)`, and
`flyerbase-emulator -vectors specs.json` serves it locally with the `hash`
provider.

## Swarms

A `Swarm` groups agents around shared state, as in
[section 4 of the agents spec](architecture/agents.md#4-swarm-coordination).
It is a manifest like `Agent` and `Model`, loaded with `v1alpha1.LoadSwarm`
([`swarm_types.go`](../api/v1alpha1/swarm_types.go)). Issue #241 tracks the
parts that act on it.

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Swarm
metadata: { name: triage }
spec:
  members:                                # Agent names and the roles they work
    - { agent: flyer-extractor, roles: [extract] }
    - { agent: flyer-checker, roles: [check] }
  board: { collection: boards }           # the shared blackboard
  roles:
    - { name: extract }                   # lease defaults to 5m
    - { name: check, lease: 90s, maxHold: 1h } # maxHold defaults to 6h
  budget: { tokens: 200000, window: 24h, taskTokens: 40000 } # taskTokens: per attempt at one task
  maxHops: 6                              # lowers members' own delegation.maxHops
```

The model gateway enforces `budget`: every model call and embedding of a
member's session draws on the swarm's count for the current window, cut from
the Unix epoch so every replica agrees. Give the gateway the manifests with
`-swarms DIR` (chart `modelgw.swarms`, file name to YAML).

**Per-task caps.** While a member holds a task (its latest successful
`swarm.claim`, until it completes or releases it), the runtime tags each
model call with the task, its attempt and the brief's `maxTokens`. The
gateway counts the call on that attempt's own line,
`run/{correlation}/task/{swarm}/{id}/{attempt}` (or
`swarm/{swarm}/task/{id}/{attempt}` outside a run), caps it at the lower
of `budget.taskTokens` and the brief's `maxTokens`, and holds each answer
to what the task has left. The brief can only lower the swarm's cap, and
the gateway takes `taskTokens` from its own manifests, so a member cannot
raise it. Past the cap the call is refused with `402` and `"scope":
"task"`, the gateway records `swarm.v1.taskBudgetExhausted`, and the
runtime releases the task as `too_big` with what it spent and ends the
session, so the lead can split or drop it. A client other than the
runtime should release it itself (`too_big` or `out_of_time`). A rejected
task reopened for another attempt starts a new count. `swarm.claim` tells
the worker its `attempt` and `tokenCap`; `swarm.complete` and
`swarm.release` record the attempt's `tokens` on the task, a rejection
keeps them in `attempts`, and the console shows them on the task's card.
`model.v1.usage` and `agent.v1.step` carry the task and its running count.
A call refused because its swarm run used its tokens or is over records
`swarm.v1.runRefused` with reason `budget` or `stopped`.
A lead's goal is not a held task: the run's budget bounds it.

**Board tools.** Run a member with `-swarm swarm.yaml` and grant it any of
the board tools in `spec.tools` (`platform: swarm.post` and so on). The board
is documents in `board.collection`, written through the Data API with the
member's own credentials, so the rules decide who reads and writes it, and
members see each other's posts through document triggers on that collection.

| Tool | Does |
|---|---|
| `swarm.post` | Writes `{board}/{id}` with `topic`, `data` and `author`. With a `role`, the post is a task (`status: open`) for that role. Without an id, one is derived from the call, so a retried step does not post twice. |
| `swarm.claim` | Claims an open task for one of the member's roles with a conditional write on the version it read: of members racing for a task exactly one gets `claimed: true`, the rest get `claimed: false` and a reason. A claim holds for its role's `lease`; after that another member may take the task over. |
| `swarm.complete` | Sets `status: done` and `result` on a task the member holds. |

**Leases.** A claim lasts for its role's `lease` from the claim or the
last `swarm.heartbeat`, and never past the role's `maxHold` from the claim
(default 6h), heartbeats or not. A claim that runs out lapses. A member
taking the task over keeps the lapsed attempt in the task's `attempts`, and
the console's run controller (`console.runs.enabled`) puts lapsed tasks
back to `open` on its next pass, so members are woken to claim them again.
The holder of a lapsed claim can't heartbeat or complete it. A lead's claim
on a goal does not lapse; the run's rounds, budget and stop bound it.

| Tool | Does |
|---|---|
| `swarm.heartbeat` | Renews a claim the member holds for another lease, capped at the maximum hold, with a conditional write. Answers the new `expiresAt` and `holdEndsAt`. |

Reads may trail the commit log by a moment. A stale read can only make a
claim lose, never let two win, because the write is conditional on the
version read; the tools read again a few times before giving up. `-swarm`
also lowers the member's hop limit to the swarm's `maxHops`.

Validation refuses a member listed twice, a member role that is not declared,
a declared role no member takes (its tasks would never be claimed), and
leases, windows and hop limits out of range.

**Lead and verifier.** A swarm may name a `lead` that plans and a
`verify` member that checks, both optional
([ADR-0015](adr/0015-swarm-runs.md#lead-and-verifier)):

```yaml
spec:
  members:
    - { agent: planner }                       # no roles: it plans, it does not work tasks
    - { agent: fixer, roles: [work] }
    - { agent: reviewer }                      # no roles, not the lead: it never checks its own work
  lead: { agent: planner, maxTasks: 20, maxRounds: 3, maxStalls: 3 }
  verify: { agent: reviewer, per: task, required: true, maxAttempts: 3 }
```

With a lead, every run's goal goes to the lead (role `lead`, which
`spec.roles` may not declare). The lead claims it, splits it into task
briefs with `swarm.plan`, and completes it with `swarm.complete` once each
planned task is finished, rejected or released. With `verify`, the verifier
records a verdict on done work with `swarm.verify`. `per: goal` (the
default) checks the goal's result; `per: task` checks each planned task.
`required` makes unverified work not count. Per goal, a run succeeds only
on a verified goal. Per task, a task that waits on another starts only once
that one is verified, and the lead can't complete the goal while a task is
only done.

| Tool | Who | Does |
|---|---|---|
| `swarm.plan` | lead | Posts tasks for the goal it holds. Each brief has a `role`, one `objective`, an `output` JSON Schema the result must match, `boundaries`, `dependsOn` ids, an optional `maxTokens` cap per attempt, and an optional `check` naming a [shared problem's task](problems.md) whose platform verdict decides it. An optional `ledger` (facts, bet, ruledOut, decisions) is kept on the goal. Refused past `maxTasks` tasks or `maxRounds` plans per goal (defaults 20 and 3). |
| `swarm.verify` | verifier | Sets done work `verified` or `rejected` with `findings`, a list of `checks` it ran, and the version it judged. A failed check can't be overruled: `verified` is refused while any check failed, and for a brief with a `check`, unless the checker's newest verdict on the hand-in passed. A rejected planned task goes back to `open` with the failed attempt kept on it until its `maxAttempts` (default 3) run out. After that it stays `rejected`. |
| `swarm.release` | any member | Hands back a claimed task without a result, with a reason: `spec_seems_wrong`, `needs_other_task`, `too_big`, `out_of_time` or `other`. Use it instead of faking a result. The lead decides what happens next. |

**Tasks the platform checks.** A brief's `check: {problem, task}` names a
shared problem's task ([docs/problems.md](problems.md)). The worker hands
its change in to that task at the problem's desk, and its result names the
hand-in as `handin`: `swarm.complete` refuses a result without one. The
verifier can still reject the work for any reason, but `swarm.verify`
refuses `verified` unless the hand-in is on that problem's task and the
checker's newest verdict on it (from the `verdicts` collection, which only
the checker writes) has outcome `pass`. A missing verdict refuses too, so
the verifier waits for the checker or rejects. The verifier's token needs
to read the problem's hand-ins and verdicts.

**Stalls.** Each planned task that ends a try moves its goal's stall
count. A verified task resets it (a done one does too, unless tasks must be
verified), and a rejection or a release adds one. At `lead.maxStalls`
setbacks in a row (default 3) the goal stalls: its open tasks become
`paused`, the goal gets `stalled: true` and a `setbacks` summary (attempts,
findings, release reasons), and that write wakes the lead. The lead's next
`swarm.plan` is the replan. It lists in `resume` the paused tasks to keep,
and the rest become `canceled`. Tasks already claimed keep going. A goal
that has used up `maxRounds` can still be completed with what is finished.

`swarm.complete` also checks a result against its brief's `output` schema.

**Waking only for work.** In a swarm with a lead, every member's trigger
sees every board write, and most writes (claims, heartbeats, other roles'
tasks) are no work for it. Before any model call the runtime skips them
(outcome `ignored`, no session recorded): the lead wakes for an open goal,
its own goal once it stalls, and the last planned task of its goal ending;
a worker for an open task of its roles that waits on nothing, and for a
finished task that one of those waited on (with a note naming it); the
verifier for done work it checks. Swarms without a lead wake as before.
The hosted demo's weekend-guide swarm
([`examples/flyer-triage/agents/guide`](../examples/flyer-triage/agents/guide))
runs this way.

**Independence by person.** The verifier never verifies its own claim, and
for members with `delegation.mode: onBehalfOf` it also can't verify work
done for the person it acts for. Claims and verdicts record that person as
`onBehalfOf`, and `swarm.verify` refuses when the two match, so one
person's agents (say their Claude Code and their Codex, signed in as
[client agents](auth-api.md#client-agents)) never vouch for each other.
Members in `self` mode act for no one and are compared by agent only.
Grant the tools in `spec.tools` like the others. The runtime offers
`swarm.plan` only to the lead and `swarm.verify` only to the verifier.

**Watching and launching.** The [console](console.md) shows each swarm's
budget, members, board and sessions, with a live feed of their activity. A
`SwarmRun` gives a swarm one goal, with its own budget, status and stop
([runs](console.md#runs), [ADR-0015](adr/0015-swarm-runs.md)).

## Prompt and model changes

A change to an Agent's prompt, model, tools or budget is a new revision
(`PROGRAM revision agent.yaml` prints it), and it ships through the
[rollout engine](rollouts.md) as kind `agent`, target the agent's name. Two
steps come before any user sees it.

**Replay.** Run past triggers through the live and the candidate revision,
both in shadow, and compare the writes each asks for:

```sh
flyerbase-agent replay -agent agent.yaml -candidate next.yaml \
  -stream FB_DEMO_DEV_STORAGE -since 24h -limit 50 [-json]
```

The report lists, per trigger, every field that differs
(`write 0 data.venue: "Millbrook Park" -> (none)`), the outcomes and the
tokens each revision used. Replays are recorded and idempotent, so running
one again costs no model calls. A demo can score both sides against its own
golden answers; `examples/flyer-triage/replay_test.go` does this for the
extractor. On-behalf-of agents can replay only triggers inside the Auth
API's event delegation window (`-max-event-age`, default 7 days).

**Canary.** Start the agent replica with every revision in play and
`-rollouts-bucket`, so it follows the agent's release pointer:

```sh
flyerbase-agent -agent agent.yaml -candidate next.yaml -rollouts-bucket FB_DEMO_DEV_ROLLOUTS
```

| Pointer | What the replica does |
|---|---|
| `mirror` | Stable serves every session; the candidate runs the same session in shadow |
| weight N | N percent of new sessions go to the candidate, chosen by `Traffic.Pick(rollout, session)` |
| weight 100 | The candidate is live |
| weight 0 | Rollback: new sessions go to stable |

A session is the unit of traffic. Picks are sticky as the weight grows, and
a session that has already started finishes on its revision, even after a
rollback, so no trigger is handled twice. A replica that lacks one of the
pointer's revisions refuses it and keeps serving its live revision.

Checks read `flyerbase_agent_sessions_total{agent, revision, outcome, shadow}`
and `flyerbase_agent_session_tokens_total`, for example the candidate's
failure rate:

```promql
sum(rate(flyerbase_agent_sessions_total{revision="{{candidate}}",outcome!~"done|ignored"}[10m]))
/ sum(rate(flyerbase_agent_sessions_total{revision="{{candidate}}"}[10m]))
```

In `mirror` mode the router also compares each stable session with the
candidate's shadow as soon as both end, the way a replay does: the outcome,
then the writes each asked for, field by field. It counts the result in
`flyerbase_agent_shadow_comparisons_total{agent, stable, candidate, diverged}`,
where `diverged` is `true`, `false` or `error` (the shadow failed), and logs the
diff of a session that diverged. A divergence gate before any traffic moves:

```promql
sum(rate(flyerbase_agent_shadow_comparisons_total{candidate="{{candidate}}",diverged!="false"}[10m]))
/ sum(rate(flyerbase_agent_shadow_comparisons_total{candidate="{{candidate}}"}[10m]))
```

A prompt that depends on a rules change ships with it as one `release`.
