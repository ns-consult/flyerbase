# Agents, swarms and the mesh-of-meshes lens

| | |
|---|---|
| Status | Accepted baseline, merged at Nick's request on 2026-12-17. The recommendations in section 10 are the working defaults until a spike says otherwise. |
| Date | 2026-12-17 |
| Extends | [Architecture spec](spec.md) |

This document answers two questions about the baseline architecture:

1. How does it handle agentic reasoning and agent swarms?
2. What should it take from the paper *Mesh of Meshes: Event-Native Convergence of
   Service, Data, and Agent Architectures for AI-Ready Enterprises* (Sigurjonsson
   and Singh, Western Governors University)?

Maturity statements are as of December 2026 and sourced in [section 11](#11-sources).

---

## 1. Verdict

The baseline is already most of an agent platform, for one reason: an agent is an
event consumer with an identity, and the baseline makes events durable, ordered and
replayable and makes every identity pass through one decision service.

| The baseline already gives agents | It does not yet give them |
|---|---|
| A durable, ordered, replayable log to reason over and coordinate through | An agent principal with delegated, attenuating authority |
| Wake-on-event compute that scales to zero between steps | Causality metadata and loop protection in the event envelope |
| Optimistic concurrency, work queues and schedules for coordination | A model gateway, tool registry and sandbox for generated code |
| One decision service with decision logs | Budgets, taint tracking and human approval as policy inputs |
| Realtime fan-out to people watching an agent work | A fast path for token streams that bypasses the commit log |
| Revisions with shadow and canary | Evaluation-driven rollout of prompts, models and tool grants |

Six additions close the gaps. They are specified in sections 3 to 7 and listed as
amendments in section 9.

---

## 2. What agents need from a backend

| Need | Why it is different from a normal function |
|---|---|
| Identity and delegated authority | An agent acts for someone. Its power must be no more than what it was granted and no more than what that person could do. |
| Durable reasoning | A task runs for minutes or days across many model and tool calls and must survive restarts without repeating side effects. |
| Memory | Working context, shared state, long-term recall and history, each with provenance. |
| Tools | Typed, discoverable, permissioned capabilities, including the platform's own data. |
| Coordination | Many agents sharing work without a central brain, without duplication and without stepping on each other. |
| Model access | Key custody, token limits, fallback, cost attribution. |
| Isolation | Generated code and browsing are untrusted and need a stronger boundary than a container. |
| Human oversight | Approvals that block an action and stay attached to it afterwards. |
| Cost control | A runaway loop spends real money. |
| Observability and audit | Which agent acted, for whom, on whose approval, under which rules, at what cost. |
| Safe change | A new prompt or model is a behaviour change with no compiler to catch regressions. |

Industry reporting from KubeCon North America 2026 names governance, not runtime
availability, as the bottleneck for production agents: knowing which agent acted
and who authorized it, keeping approvals attached to changes, exporting records in
an open format, and seeing per-action cost. Those are the needs this design leans into.

---

## 3. Agent model

### An agent is a principal plus a workload

An `Agent` resource bundles what a `Function` has (code, triggers, revisions) with
what makes it an agent:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Agent
metadata:
  name: support-triage
spec:
  runtime: { image: registry.example/support-triage@sha256:... }
  model: { ref: default-reasoning }          # a Model resource
  prompt: { ref: support-triage-prompt-v7 }  # versioned artifact
  triggers:
    - type: dev.flyerbase.document.v1.created
      subject: documents/tickets/*
  tools:                                     # everything else is denied
    - platform: data.query
      scope: { collections: [tickets, kb] }
    - function: send-reply
      risk: high                             # needs approval, see section 5
    - mcp: { server: crm, tools: [lookup_customer] }
  delegation: { mode: onBehalfOf, maxHops: 3 }
  budget: { tokensPerSession: 200000, toolCallsPerSession: 50, wallClock: 30m }
  memory: { session: 30d, semantic: { collection: kb, embed: true } }
```

Each revision of this resource is immutable. Code, prompt, model binding and tool
grants change together or not at all.

### The reasoning loop is an event loop

There is no long-running agent process. A session is a subject in the log and each
step is one short invocation woken by the previous step's event.

```mermaid
sequenceDiagram
  autonumber
  participant U as User client
  participant L as Event log
  participant A as Agent revision
  participant P as Rules engine
  participant M as Model gateway
  participant T as Tool

  U->>L: message event on the session subject
  L->>A: deliver event, wake from zero
  A->>L: read session events up to this sequence
  A->>M: prompt, within budget
  M-->>A: model asks for tool X
  A->>L: append step event, tool X requested
  L->>A: deliver step event
  A->>P: may this agent call X for this user?
  P-->>A: allow, deny with reason, or approval required
  A->>T: call tool with idempotency key
  T-->>A: result
  A->>L: append tool result event
  Note over L,A: repeat until a final answer event is appended
  L-->>U: realtime gateway shows each step as it commits
```

Consequences:

- **Durability is free.** A crashed step is redelivered. Session state is a fold
  over the session's events, so recovery is a read.
- **No duplicated side effects.** Each tool call carries the id of the step event
  that requested it as an idempotency key.
- **Scale to zero.** An agent waiting on a slow tool, a person or a schedule
  consumes nothing.
- **Fork and replay.** A session can be branched from any sequence to explore an
  alternative, and replayed against a new revision for evaluation.
- **Sessions are documents.** Clients watch an agent work through an ordinary
  realtime listener, governed by ordinary rules.

For orchestration that is easier to write as code than as choreography, Dapr
Workflow and Dapr Agents (1.0 since March 2026, Python) run inside the agent's
pod. The contract with the platform is the same: steps and tool calls are events.

### Two speeds of data

| Path | Carries | Transport | Durable |
|---|---|---|---|
| Commit path | Steps, tool calls, results, decisions, messages | JetStream stream | Yes |
| Stream path | Token-by-token model output, progress ticks | Core NATS subjects through the realtime gateway | No |

Token streams must not go through the commit log. They are high volume, low value
after the fact, and the single committer per database is the wrong place for them.
The final text of a step is committed once.

### Memory

| Kind | Where it lives | Notes |
|---|---|---|
| Working | The session's events | Bounded by retention. Summaries are themselves events. |
| Shared | Documents in the project database | Same rules, same listeners, same triggers as any other data. |
| Semantic | A vector projection built from the log | Just another projection generation, so re-embedding with a new model is a blue-green rebuild. pgvector on the Postgres projection is the default candidate. |
| Episodic | The log archive in object storage | Queryable history for evaluation and audit. |

Every memory item records the event that created it. Retrieval is authorized like
any read, so an agent acting for a user cannot recall what that user cannot see.
Forgetting is a tombstone event plus retention, which propagates to every projection.

### Tools

| Kind | How it is defined | Example |
|---|---|---|
| Platform capability | Generated from the data contract (section 8) | Query a collection, write a document, publish to a topic |
| Function as tool | A `Function` with a tool schema | `send-reply` |
| External | An MCP server reached through the egress gateway | A CRM lookup |

All three are exposed to agents through the Model Context Protocol and to other
organizations' agents through A2A at the edge. Internally agents talk through
events, not through either protocol. Every call is a decision by the rules engine
and a pair of events, `tool.v1.called` and `tool.v1.returned`.

### Model access and isolation

- **Model gateway.** Provider credentials never reach agent code. The gateway
  enforces token-based rate limits and budgets, does fallback, and emits usage
  events. Candidates are Agent Router (the former Envoy AI Gateway) and
  agentgateway, both now hosted by the Agentic AI Foundation. Self-hosted models
  sit behind the same gateway on KServe (Incubating).
- **Sandbox.** Generated code, browsers and shells run in the Kubernetes Agent
  Sandbox project's `Sandbox` resources, with warm pools for start-up time and
  gVisor or Kata Containers for isolation. They never run in the agent's own pod.

---

## 4. Swarm coordination

A swarm is many agents sharing a set of subjects. The backbone already has the
primitives. This mapping follows a pattern published by a team that built agent
coordination on NATS, adjusted to this design.

| Coordination need | Primitive |
|---|---|
| Shared blackboard | Documents in a swarm database. Every agent sees changes through listeners. |
| Broadcast | Subject fan-out on `fb.{project}.{env}.swarm.{id}.board.>` |
| Direct message | Per-agent inbox: a durable consumer that holds messages while the agent is busy or scaled to zero |
| "Any agent with role X" | Work-queue stream per role. Exactly one available agent claims each job. |
| Claiming a task | Conditional write on the task document with its expected version. One writer wins, the rest see a conflict and move on. |
| Leases | The claim carries an expiry. A schedule event releases stale claims. |
| Presence and capabilities | Key-value bucket with heartbeats and time to live |
| Tallies and votes | Counter streams, available since NATS 2.12, or a reducer function over vote events |
| Orchestration | A workflow that publishes tasks and awaits result events |
| Choreography | Triggers. Agents react to each other's results with no coordinator. |
| Sender authenticity | The sender's identity is a subject token that the broker checks against the agent's credential, so one agent cannot publish as another |
| Tenant isolation | One NATS account per project environment, deny-by-default permissions per agent |

Claiming by conditional write is stigmergy with compare-and-swap: agents coordinate
by changing shared state, and the log's concurrency control makes each change
atomic. No lock service and no central scheduler are needed.

### Swarm hazards and controls

| Hazard | Control |
|---|---|
| Feedback loops and event storms | Every event carries `correlationid`, `causationid` and `hops`. The dispatcher drops deliveries past a hop limit and raises `swarm.v1.loopDetected`. |
| Runaway cost | Budgets per session, per correlation and per swarm, enforced at the model gateway and as policy context. Exhaustion is an event, not a silent failure. |
| Write hot spots | A swarm gets its own database, and therefore its own committer. Agents keep scratch work in their session streams and publish only results to shared state. |
| Thundering herd | Work queues instead of fan-out for work. Per-consumer limits on unacknowledged deliveries. Concurrency caps per agent. |
| Conflicting edits | Version preconditions, then retry with fresh state. Counters where commutative merging fits. |
| Prompt injection | Authority comes only from the delegation chain, never from content. Events derived from untrusted content carry a `taint` label that follows the causation chain, and policy forbids high-risk tools on a tainted chain without approval. |
| Lost work | At-least-once delivery, idempotency keys, dead-letter streams with redrive. |
| Ordering assumptions | Order is guaranteed per document and per session. It is not guaranteed across them, and agents must not assume it. |

---

## 5. Authorization for agents

This extends section 8 of the spec. The engine and language do not change. Three
things are added.

**A new principal type.** `Agent` joins `User` and workload. An agent
authenticates with workload identity. When it acts for someone, the Auth API
issues an on-behalf-of token by OAuth token exchange, naming the agent as actor,
the user as subject, and a scope no wider than the request that started the chain.

**Authority only narrows.** The effective permission of any agent action is the
intersection of three things:

1. what the agent's own grant allows,
2. what the user it acts for could do directly, and
3. the scope delegated along the chain so far.

Each hop to another agent can reduce the scope and never widen it. The rules
engine evaluates the agent's policies and then the same request with the user as
principal, and both must allow.

**New decision inputs and outcomes.** Context gains `onBehalfOf`, `hops`,
`budget`, `tainted` and `approval`. Decisions gain a third outcome beside allow and
deny: **constrain**, which allows the action with obligations such as redacting
fields or requiring approval. Denials carry machine-readable reason codes so that
an agent can correct itself instead of retrying blindly.

Illustrative Cedar:

```cedar
// An agent may call only the tools it was granted, within its hop limit.
permit (
  principal is Agent,
  action == Action::"invokeTool",
  resource is Tool
) when {
  resource in principal.grantedTools &&
  context.hops <= principal.maxHops
};

// Delegated scope can only narrow along the chain.
forbid (
  principal is Agent,
  action,
  resource
) when {
  context has onBehalfOf &&
  !context.delegatedScopes.contains(context.requiredScope)
};

// High-risk tools need a recorded human approval and an untainted chain.
forbid (
  principal is Agent,
  action == Action::"invokeTool",
  resource is Tool
) when {
  resource.risk == "high" &&
  (!(context has approval) || context.tainted)
};
```

**Human approval.** An approval request is a document the agent can create but not
resolve. The approver's client sees it through a listener and writes the decision.
That write is an event, the waiting step resumes, and the approval's id travels in
the envelope of everything done under it. The approval stays attached to the action
permanently.

**Analysis before deploy.** Because Cedar is analysable, "what is the most this
agent could ever do" can be answered for a revision before it is released, and the
semantic diff from the spec applies to tool grants as it does to data rules.

Two external signals support the earlier choice of Cedar here. Amazon Bedrock
AgentCore's policy feature, generally available since March 2026, uses Cedar to
control agent-to-tool calls. An AWS reference design from July 2026 models
multi-agent chains the same way as above: the agent is the principal, the
originating user and delegation depth are context, and scope is attenuated by
token exchange.

---

## 6. Safe change for agents

A new prompt or model can change behaviour with no code change. The spec's
progressive delivery applies with an agent revision as the unit.

| Stage | For an agent revision |
|---|---|
| Preview | Replay recorded sessions from the log archive against the candidate. Compare outcomes offline. |
| Shadow | The candidate receives the same live events with every tool in dry-run mode. Its proposed actions are recorded as `agent.v1.shadowStep` and compared with the live revision's. |
| Canary | New sessions for a cohort start on the candidate. Running sessions stay pinned to the revision they started on. |
| Analysis | Promotion gates on task success, cost per session, policy denial rate, approval rate, loop detections and shadow divergence. |
| Roll back | Move the pointer. Sessions started on the bad revision can be forked from their last good step onto the previous one. |

Session pinning also resolves a caveat in the spec's section 12, that splitting
events by percentage can send neighbouring events for one key to different
revisions. For agents the split is by session, never by event.

---

## 7. Observability and audit

- One trace per session through the same `traceparent` propagation. Model and tool
  spans follow the OpenTelemetry generative AI semantic conventions. Those were
  still not marked stable in 2026, so the version is pinned and upgrades are deliberate.
- Usage events from the model gateway give cost per step, session, agent, user and swarm.
- The audit question "which agent acted, for whom, on whose approval, under which
  rules" is answered by fields on the committed event itself: `authid`,
  `onbehalfof`, `approvalid`, `agentrevision`, `rulesetrevision`.
- Lineage of any document or memory item is its causation chain.

---

## 8. The mesh-of-meshes lens

### What the paper argues

Service mesh, event mesh, data mesh and agent orchestration are usually built
separately, which fragments governance, observability and operations. The paper
proposes converging them by sharing five things: contracts, events, metadata,
governance and telemetry. Its main ideas:

- Events are the universal interoperability primitive across all four domains.
- One declarative contract per data product provisions its service interfaces,
  topics, storage, agent access, governance and observability.
- A messaging metadata model (M3) gives events, services, data products and agent
  interfaces shared semantic, lineage and governance context.
- A data services layer serves one governed product through REST, GraphQL, MCP,
  topics and analytical engines.
- Governance is the same for humans and agents: identity and context, then a
  relationship check, then a policy check that can allow, deny or constrain, then
  access, then audit.
- Five candidate metrics for how converged a platform is.

It is a conceptual architecture with a small prototype (browser telemetry through
Pulsar into Delta Lake, queried by StarRocks) and qualitative observations only.
It reports no latency, throughput or policy numbers and says so. It is useful to
us as a framing and a checklist, not as evidence that any particular choice performs.

### How Flyerbase maps onto it

| Paper | Flyerbase |
|---|---|
| Service mesh | Edge plane and stateless API plane |
| Event mesh | NATS JetStream and Knative Eventing |
| Data mesh | Commit log, projections, archive |
| Agent mesh | This document |
| Shared control plane | Rules engine, Kubernetes resources, OpenTelemetry |
| ReBAC then policy-as-code | OpenFGA then Cedar. Same split, different engines. |
| Events as universal primitive | Stronger here: the log is the source of truth, not only the integration layer |

The paper is a convergence layer over systems an enterprise already has. Flyerbase
is one product built on one log, so it gets the convergence by construction. The
paper independently arrives at the same governance split and the same view of
events, which is mild confirmation of the baseline.

### What we should adopt

**1. One contract per data product.** The spec has many small resources:
collection, index, projection, rules, topic. The paper's contract is a better
front door. Add a `Contract` resource that declares a product once and from which
the controller generates the rest.

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Contract
metadata: { name: tickets }
spec:
  owner: support-team
  schema: { ref: tickets-v3, compatibility: backward }
  storage: { collection: tickets, indexes: [[status, createdAt]] }
  events: { replay: true, retention: 90d }
  serving: { api: true, realtime: true, mcp: true, analytics: true }
  governance: { rules: tickets-rules, lineage: required, audit: required }
  metadata: { sensitivity: internal, purpose: [support], context: customer-support }
```

The small resources remain as the generated, inspectable layer underneath.

**2. Governance metadata on every event.** Add `sensitivity`, `purpose` and schema
reference to the envelope beside the causality fields. This enables policy-aware
propagation: the rules engine can refuse to deliver a restricted event to a
subscriber, human or agent, whose purpose does not match.

**3. One product, every surface.** `serving` in the contract turns on a request
API, realtime listeners, an MCP tool set and an analytical table for the same
data under the same rules. Agents get governed data access without anyone writing
a tool.

**4. Make the archive an open table format.** The spec's cold log is "compressed
event segments". The paper's zero-copy point is that events should be written once
into an open lakehouse format that analytical engines read directly. Writing the
archive as Apache Iceberg tables makes the durable record and the analytical
product the same bytes. This is a small change to the archiver with a large payoff.

**5. Constrain as a decision outcome.** Adopted in section 5. The paper's example,
where a gateway blocks an agent's message containing protected information and the
agent regenerates a compliant one, is exactly why denials need reasons an agent can
act on.

**6. Convergence metrics as exit criteria.** Adapted to our terms:

| Paper metric | Flyerbase meaning | Target |
|---|---|---|
| Event-to-query latency | Commit to readable in the projection | Already the validation gate for decision 2 |
| Policy consistency rate | The same request gets the same decision through API, realtime, MCP and analytics | 100%, tested per release |
| Trace correlation completeness | Share of expected spans linked across gateway, rules, commit, trigger, agent and tool | Tracked from phase 1 |
| Agent access readiness | Share of agent-reachable resources that are governed | 100% by construction. Any other value is a bug. |
| Mesh coverage ratio | Share of interfaces generated from contracts | Rises as `Contract` replaces hand-written resources |

**7. Federation.** A mesh of meshes at organization scale is projects sharing data
products. NATS account exports and imports give governed sharing of a product's
subjects between projects, and leaf nodes extend a project to another cluster or
to the edge. This stays in the later scale phase but the contract should have a
`share` field from the start.

### Where we deliberately differ

- Technology: the paper uses Pulsar or Kafka, Delta Lake, StarRocks, SpiceDB, OPA
  and Istio. Our decisions stand. Its own text treats these as interchangeable.
- The paper does not cover agent memory, swarm coordination mechanics, loop and
  cost control, or progressive delivery. Sections 3 to 6 here go further.
- It names the shared control plane as a bottleneck risk. Our rules engine is
  stateless and replicated. The bottleneck we carry instead is the per-database
  committer, mitigated for swarms in section 4.

---

## 9. Amendments to the baseline

| Area | Change |
|---|---|
| Event envelope | Add `correlationid`, `causationid`, `hops`, `onbehalfof`, `agentrevision`, `approvalid`, `sensitivity`, `purpose`, `taint` |
| Event families | Add agent (`session`, `step`, `shadowStep`), tool (`called`, `returned`), approval, budget, swarm |
| Principals | Add `Agent` with on-behalf-of delegation |
| Decision API | Add the constrain outcome, obligations and reason codes |
| Resources | Add `Agent`, `Model`, `Swarm`, `Contract`. A `Function` may declare a tool schema. |
| Edge | Add an egress model gateway and MCP and A2A endpoints |
| Compute | Add sandboxes for generated code |
| Realtime | Add a non-durable stream path for token output |
| Archive | Write Iceberg tables instead of opaque segments |
| Projections | Add an optional vector projection |
| Rollouts | Add session pinning and evaluation gates |
| Phases | Agents land after phase 3, since they depend on rules rollout and replay. The envelope fields land in phase 1 because adding them later means rewriting history. |

The envelope fields, the agent principal, the new resource kinds and the phase
change are applied to the spec in the same pull request as this document.

---

## 10. Open decisions

**A1. Agent runtime contract.** Recommended: the native event-step loop in
section 3 as the platform contract, with Dapr Agents supported on top. Alternative:
adopt kagent (CNCF Sandbox since May 2025), which targets agents that operate
Kubernetes itself more than application agents.

**A2. Model gateway.** Agent Router or agentgateway. The first comes from the
Envoy lineage we already run at the edge. Needs a spike on budgets and usage events.

**A3. How much reasoning to persist.** Recommended: commit step summaries, tool
calls and results, not raw token streams or hidden reasoning. Make it configurable
per agent because some audits will want more and some data policies will want less.

**A4. Taint granularity.** Per event is simple and conservative. Per field is
more useful and much harder. Start per event.

**A5. Contract implementation.** A dedicated controller, or a Crossplane
composition over the small resources.

**A6. Iceberg for the archive.** Recommended yes. Needs a catalogue choice and a
check on write latency for small, frequent commits.

**A7. Vector projection.** pgvector in the existing Postgres projection, or a
dedicated engine. Start with pgvector.

**A8. A2A exposure.** Whether cross-organization agent calls are in scope for the
first agent release. Recommended: no. Expose MCP first.

---

## 11. Sources

Checked on 2026-12-17.

- Mesh of Meshes paper: <https://meshofmeshes.ai/papers/meshes_csce2026_updated.pdf>
- Coordinating agent teams on NATS: <https://nats.io/blog/coordinating-ai-agent-teams-on-nats/>
- Dapr Agents 1.0: <https://www.cncf.io/announcements/2026/03/23/general-availability-of-dapr-agents-delivers-production-reliability-for-enterprise-ai/>
- Agent governance at KubeCon North America 2026: <https://futurumgroup.com/insights/ai-agents-gain-an-open-runtime-as-agent-governance-lags-at-kubecon-cloudnativecon-na-2026/>
- Least privilege in multi-agent chains with Cedar: <https://aws.amazon.com/blogs/security/enforce-least-privilege-authorization-in-multi-agent-ai-chains-using-cedar/>
- AgentCore policy general availability: <https://aws.amazon.com/about-aws/whats-new/2026/03/policy-amazon-bedrock-agentcore-generally-available>
- Kubernetes Agent Sandbox: <https://agent-sandbox.sigs.k8s.io/docs/>
- kagent in the CNCF: <https://www.cncf.io/projects/kagent/>
- Agentic AI Foundation projects, MCP and A2A: <https://aaif.io/llms-full.txt>
- OpenTelemetry generative AI conventions: <https://opentelemetry.io/docs/specs/semconv/gen-ai/>
- NATS 2.12 counters and batches: <https://docs.nats.io/release-notes/whats_new/whats_new_212>

Stated from general knowledge and not checked against a current source: OAuth
token exchange as the delegation mechanism, pgvector, Apache Iceberg, NATS account
exports and leaf nodes, and the details of Cedar's analysis tooling. The AgentCore
announcement and the stability status of the OpenTelemetry conventions were seen
as search result titles and not read. The Cedar policies are illustrative. They
parse with the Cedar formatter but have not been validated against a schema.
