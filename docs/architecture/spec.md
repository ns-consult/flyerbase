# Flyerbase architecture spec

| | |
|---|---|
| Status | Accepted baseline. Decisions 1 to 3 in section 16 were confirmed by Nick on 2026-12-17. |
| Date | 2026-12-17 |
| Scope | Whole-platform architecture. No code exists yet. |
| Companion | [Agents, swarms and the mesh-of-meshes lens](agents.md) |

Flyerbase is an open source, event-driven application platform with the developer
experience of Firebase, running entirely on Kubernetes and assembled from CNCF and
other open source projects wherever a credible one exists.

Three constraints shape everything below:

1. **Events first.** Every state change is a durable, replayable event. Triggers,
   realtime listeners, indexes, audit and replication are all consumers of the same log.
2. **Storage decoupled from compute.** Durable state lives in a log and in object
   storage. Everything that serves requests is stateless or rebuildable.
3. **Authorization fully decoupled.** Access rules are a separately deployed,
   separately versioned artifact evaluated by a dedicated decision service, in the
   spirit of Firebase Security Rules. No authorization logic lives in the database,
   the API code or the functions.

A fourth requirement was added during drafting: **do what Firebase does not**,
starting with blue-green and canary deployment of every deployable artifact.

Project maturity statements are as of December 2026 and are sourced in
[section 18](#18-sources). Where something is my inference rather than a checked
fact, it is marked "unverified".

---

## 1. Summary of recommended decisions

| Area | Recommendation | CNCF status | Main alternative |
|---|---|---|---|
| Event envelope | CloudEvents 1.0 | Graduated | none worth considering |
| Event backbone | NATS JetStream | Graduated (Nov 2026) | Kafka via Strimzi (Incubating) |
| Trigger routing | Thin dispatcher on JetStream consumers, scaled by KEDA ([ADR-0006](../adr/0006-trigger-dispatcher.md)) | NATS and KEDA Graduated | Knative Eventing with the NATS broker |
| Functions | Knative Serving + Knative Functions, images built with Buildpacks | Graduated | wasmCloud (Incubating), SpinKube (Sandbox) |
| Source of truth for data | The commit log. Query stores are projections. | n/a | Store-first with change data capture |
| Default projection store | PostgreSQL JSONB via CloudNativePG | Incubating (Nov 2026) | DocumentDB extension, TiKV (Graduated) |
| Blobs and cold log | Any S3-compatible object store, bring your own | Rook is Graduated | SeaweedFS, Garage. Not MinIO. |
| Authorization engine | Cedar policies behind an AuthZEN-shaped decision API | Sandbox (Jan 2026) | OPA/Rego (Graduated), CEL-native engine |
| Relationship data for authz | OpenFGA | Incubating (Nov 2025) | Cedar entity hierarchy only |
| Identity | Keycloak behind a thin Auth API | Incubating | Ory Kratos + Hydra |
| Edge | Envoy Gateway on Gateway API | Envoy is Graduated | Istio, Contour |
| Flags and remote config | OpenFeature + flagd | Incubating | GrowthBook, Flipt |
| Progressive delivery | Knative revisions and Gateway API weights, analysis by Argo Rollouts | Argo is Graduated | Flagger (Flux, Graduated) |
| Control plane | Kubernetes CRDs, reconciled by operators, delivered by GitOps (Argo CD or Flux) | Graduated | none |
| Observability | OpenTelemetry end to end, Prometheus | Graduated | none |

The three decisions that most change the shape of the system are the authorization
language, log-first versus store-first, and NATS versus Kafka. All three are now
decided as recommended: Cedar with OpenFGA, the event log as the source of truth,
and NATS JetStream. [Section 16](#16-decisions) records the alternatives and the
spikes that should still validate each choice.

---

## 2. Goals, non-goals and principles

### Goals

- Cover the Firebase "Build" surface: auth, document database with realtime sync,
  object storage, functions with triggers, hosting, push messaging, remote config,
  app attestation, and security rules.
- Run on any conformant Kubernetes cluster, from a laptop `kind` cluster to
  multi-cluster production, with the same manifests.
- Make every deployable artifact an immutable revision that can be previewed,
  shadowed, canaried, switched and rolled back.
- Speak open protocols at every seam so each component can be replaced.

### Non-goals for the first versions

- Wire compatibility with Firebase SDKs or the Firestore protocol. The API should
  feel familiar, not be a clone. A rules transpiler is a possible later migration aid.
- Product analytics, crash reporting, test lab, A/B experiment analysis and
  generative AI features. Section 5 notes where they would plug in.
- A hosted multi-tenant SaaS. Tenancy is designed in, operating a public service is not.

### Principles

1. **The log is the database. Stores are caches.** If a store can be rebuilt from
   the log and object storage, losing it is an inconvenience and replacing it is a
   deployment, not a migration.
2. **Stateless by default.** A component may hold durable state only if it is the
   log, the object store, or a projection that is declared rebuildable.
3. **One decision point.** Every request from every kind of principal, including
   server-side code, is authorized by the same decision service and leaves a
   decision record.
4. **Kubernetes is the control plane.** Projects, databases, rules, functions,
   buckets and sites are custom resources. There is no second control plane database.
5. **Revisions, not mutations.** Deploying never edits a running thing in place.
6. **CNCF first, interfaces always.** Prefer graduated and incubating projects.
   Hide each behind a narrow interface so the choice is reversible.

---

## 3. Firebase feature surface

What Flyerbase has to match, product by product. Product names follow the current
Firebase catalogue, in which Data Connect has been renamed SQL Connect.

| Firebase product | What it does | Behaviours that matter for the design |
|---|---|---|
| Authentication | Sign-up and sign-in: email and password, email link, phone, federated OIDC and SAML, anonymous, custom tokens, MFA, multi-tenancy | Issues short-lived ID tokens (JWT) plus refresh tokens. Custom claims feed rules. Blocking functions can veto or enrich sign-up and sign-in. |
| Firestore | Document database: collections, documents, subcollections | Strongly consistent queries backed by indexes, atomic batches and optimistic transactions, realtime listeners with resume, offline cache with a pending-write queue. Enterprise edition adds pipeline queries and MongoDB compatibility. |
| Realtime Database | One JSON tree synced in near real time | Path-based listeners, presence and `onDisconnect`, very low latency fan-out. |
| SQL Connect | Client access to Cloud SQL for PostgreSQL | Typed queries with generated SDKs, now with realtime sync and offline cache. |
| Cloud Storage | User-generated files | Resumable uploads, download URLs, metadata, rules on paths, object lifecycle events. |
| Cloud Functions | Server code without servers | 2nd gen runs on Cloud Run: up to 1000 concurrent requests per instance, 60 minute HTTP timeout, 9 minute event timeout, Eventarc sources. See trigger table below. |
| Security Rules | Declarative access control for Firestore, Realtime Database and Storage | Path matching plus conditions over `request.auth`, incoming data and existing data, with cross-document `get()` and `exists()`. Deployed separately from code as immutable rulesets that a release points at. Rules are not filters: a query must be provably within the rules or it is rejected. Server SDKs bypass rules entirely. |
| Hosting | Static sites on a CDN | Immutable versioned releases, preview channels, one-step rollback, rewrites to functions. |
| App Hosting | Full-stack web frameworks deployed from Git | Build from source, server-side rendering on managed compute. |
| Cloud Messaging | Push notifications | Device token registry, topics, device groups, delivery through APNs, FCM transport and Web Push. |
| Remote Config | Server-controlled client parameters | Conditions and targeting, percentage rollouts, realtime updates, update triggers. |
| App Check | Proof that traffic comes from a genuine app | Platform attestation (App Attest, Play Integrity, reCAPTCHA) exchanged for a short-lived token checked on every backend call. |
| Extensions | Pre-packaged functions plus configuration | Install, configure, upgrade as a unit. |
| Phone Number Verification, AI Logic, Analytics, Crashlytics, Performance, Test Lab, A/B Testing, In-App Messaging, App Distribution | Assorted | Out of scope for now. |

### Cloud Functions trigger types

| Trigger family | Examples | Delivery semantics on Firebase |
|---|---|---|
| HTTP | `onRequest` | Synchronous |
| Callable | `onCall`, with auth and App Check context injected | Synchronous |
| Firestore | `onDocumentCreated`, `Updated`, `Deleted`, `Written`, and `...WithAuthContext` variants | At least once, ordering not guaranteed |
| Realtime Database | `onValueCreated`, `Updated`, `Deleted`, `Written` | At least once |
| Storage | `onObjectFinalized`, `Deleted`, `Archived`, `MetadataUpdated` | At least once |
| Auth blocking | `beforeUserCreated`, `beforeUserSignedIn` | Synchronous, can reject |
| Pub/Sub | `onMessagePublished` | At least once |
| Scheduler | `onSchedule` | Cron |
| Task queues | `onTaskDispatched` | Rate limited, retried |
| Remote Config, Test Lab, Alerts | `onConfigUpdated` and others | At least once |
| Custom events | `onCustomEventPublished` through Eventarc | At least once |

Every one of these is "an event of some type, about some subject, routed to a
handler". That is exactly the CloudEvents plus broker plus trigger model, which is
why the event backbone can be the centre of the design rather than a feature of it.

---

## 4. What Firebase does not do

These gaps are requirements for Flyerbase, not nice-to-haves.

| Gap in Firebase | Evidence | Flyerbase answer | Section |
|---|---|---|---|
| No blue-green or canary for functions in Firebase tooling | Traffic splitting for 2nd gen functions exists only by dropping down to Cloud Run commands, and the published walkthrough covers HTTP functions only | Every function is a Knative revision. Tagged preview URL, weighted traffic, instant rollback, for HTTP and event functions alike | 12 |
| Rules releases are all or nothing | A release points one slot at one ruleset. No percentage or cohort rollout is documented, and propagation takes minutes | Ruleset revisions with shadow evaluation, cohort canary, semantic diff and instant pointer rollback | 8, 12 |
| No in-project environments | Firebase recommends a separate project per environment | Environments are first-class. Ephemeral preview environments per pull request cover the whole backend, including data | 13 |
| No event replay, no ordering | Firestore triggers are at least once with no ordering guarantee | Ordered per document, replayable from any point, dead-letter streams you can inspect and redrive | 6 |
| No blue-green for data shape | Index and schema changes happen in place | Projections are rebuilt from the log side by side and reads are cut over | 7, 12 |
| Server SDKs bypass rules | Admin access is unconditional and leaves no decision record | Functions and server SDKs are principals with explicit, least-privilege policies | 8 |
| Rules are not filters | Queries that might exceed the rules are rejected | Partial evaluation turns rules into query filters where the engine supports it | 8 |
| Validation is mixed into authorization | Schema checks live in rules conditions | Schemas are declared on collections. Rules only decide access | 7 |
| Imperative deploys | `firebase deploy` pushes state. Nothing reconciles drift | Declarative resources reconciled continuously, delivered by GitOps | 13 |
| Short function time limits, no durable workflows | 9 minute cap on event functions | Durable workflows and jobs alongside functions | 10 |
| Emulator is not production | Local emulators re-implement services | The same charts run on a laptop cluster | 13 |
| Opaque internals | Limited tracing across client, rules, database and trigger | One trace from SDK call to function side effect | 14 |
| Cannot self-host or move | Proprietary protocols, fixed region | Open protocols at every seam, runs on any cluster | all |

---

## 5. Architecture overview

```mermaid
flowchart TB
  subgraph Clients
    SDK[Web and mobile SDKs]
    SRV[Server SDKs and CLI]
  end

  subgraph Edge["Edge plane"]
    GW[Envoy Gateway on Gateway API]
  end

  subgraph Identity["Identity plane"]
    IDP[Auth API and Keycloak]
    ATT[App attestation service]
  end

  subgraph Authz["Authorization plane"]
    PDP[Rules engine, Cedar]
    FGA[OpenFGA relationships]
  end

  subgraph API["Stateless API plane"]
    DAPI[Data API]
    RT[Realtime gateway]
    SAPI[Storage API]
    HOST[Hosting server]
    MSG[Messaging API]
    CFG[Config API and flagd]
  end

  subgraph Events["Event backbone"]
    LOG[(NATS JetStream: commit log and event streams)]
    KE[Knative Eventing: brokers and triggers]
  end

  subgraph Compute["Compute plane"]
    FN[Functions on Knative Serving]
    WF[Workflows and jobs]
  end

  subgraph State["Durable state"]
    OBJ[(Object storage, S3 API)]
    PROJ[(Projections: Postgres via CloudNativePG)]
  end

  SDK --> GW
  SRV --> GW
  GW --> IDP
  GW --> ATT
  GW --> DAPI
  GW --> RT
  GW --> SAPI
  GW --> HOST
  GW --> MSG
  GW --> CFG
  GW --> FN
  DAPI --> PDP
  RT --> PDP
  SAPI --> PDP
  FN --> PDP
  PDP --> FGA
  DAPI -->|append| LOG
  SAPI -->|object events| LOG
  IDP -->|identity events| LOG
  CFG -->|config events| LOG
  LOG --> MAT[Materializers]
  MAT --> PROJ
  DAPI -->|read| PROJ
  LOG --> RT
  LOG --> KE
  KE --> FN
  KE --> WF
  LOG --> ARCH[Archiver]
  ARCH --> OBJ
  SAPI --> OBJ
  HOST --> OBJ
  PROJ -.->|backups and WAL| OBJ
```

Seven planes, each replaceable behind its interface:

| Plane | Responsibility | Holds durable state? |
|---|---|---|
| Edge | TLS, routing, token verification, rate limits, traffic weights | No |
| Identity | Who is calling, and from which app | Yes, in the identity provider's database |
| Authorization | May this principal do this to that | Policies are artifacts. Relationship tuples are data. |
| API | Product APIs: data, realtime, storage, hosting, messaging, config | No |
| Event backbone | Durable ordered log, routing, retries, dead letters | Yes, hot tier |
| Compute | User code: functions, workflows, jobs | No |
| Durable state | Object storage and rebuildable projections | Yes |

### Component map

| Firebase | Flyerbase component | Built from | Notes |
|---|---|---|---|
| Authentication | Auth API | Keycloak (Incubating) for credentials, federation, MFA and realms. A thin Auth API in front for anonymous sign-in, custom tokens, and token exchange into short-lived project-scoped JWTs. | Identity events leave Keycloak through its event listener extension point as CloudEvents. Blocking triggers are synchronous calls from the Auth API to a function. |
| Firestore | Data API, commit log, materializers, projections | New stateless service, NATS JetStream, PostgreSQL JSONB on CloudNativePG | Section 7. This is the largest piece of new code. |
| Firestore MongoDB compatibility | Optional projection | DocumentDB extension for PostgreSQL (Linux Foundation, MIT, 1.0 released Nov 2026, ships a Kubernetes operator) | Gives a Mongo wire endpoint over the same data. |
| Realtime Database | Realtime gateway over a tree-shaped database kind | NATS subjects and key-value buckets | Presence and disconnect hooks come from gateway connection events. Scope is an open decision. |
| SQL Connect | Managed Postgres per project with a generated API | CloudNativePG | Deferred. Listed so the data plane leaves room for it. |
| Cloud Storage | Storage API | S3-compatible store: Rook Ceph (Graduated) in cluster, or SeaweedFS, Garage, or a cloud bucket | Resumable uploads, signed URLs, metadata, rules through the PDP. The Storage API emits object events itself so behaviour does not depend on the store's notification features. |
| Cloud Functions | Function controller | Knative Serving and Functions (Graduated), Buildpacks (Graduated Aug 2026), KEDA (Graduated) | Section 10. |
| Triggers and Eventarc | Brokers and triggers | Knative Eventing, CloudEvents | Section 6. |
| Pub/Sub | Topics | One JetStream stream, a subject per topic and a consumer per subscriber, published to through the Data API | |
| Cloud Scheduler | Schedules | JetStream message schedules, which gained cron and interval support in NATS 2.14. Knative PingSource as fallback. | |
| Cloud Tasks | Queues | JetStream work-queue streams with rate limits, backoff and max deliveries | |
| Security Rules | Rules engine (PDP) | Cedar (Sandbox), OpenFGA (Incubating), decision API shaped like OpenID AuthZEN Authorization API 1.0 | Section 8. |
| Hosting | Hosting server and Site releases | Object storage for assets, Envoy Gateway routes, cert-manager (Graduated), ExternalDNS | Immutable release manifests, preview channels, weighted switch. |
| App Hosting | Build and run from Git | Buildpacks, Tekton (Incubating) or Argo Workflows for builds, Harbor (Graduated) or any OCI registry, Knative Serving | |
| Cloud Messaging | Messaging API | New service with provider adapters: APNs, FCM transport, Web Push, UnifiedPush or ntfy | Delivery to iOS and Google-services Android devices must still pass through Apple's and Google's push gateways. Flyerbase owns the token registry, topics, fan-out and receipts. Foreground delivery can use the realtime gateway. |
| Remote Config | Config API | OpenFeature (Incubating) with flagd and the OpenFeature operator | Flag sets are resources. Percentage rollouts and targeting are native. Updates are events. |
| A/B Testing | Not in scope | GrowthBook could sit on OpenFeature | |
| App Check | App attestation service | New small service verifying Apple App Attest and Play Integrity verdicts and a web challenge, minting a short-lived JWT that Envoy Gateway verifies | No off-the-shelf open source equivalent was found. SPIFFE and SPIRE (Graduated) cover workload identity inside the cluster, not devices. |
| Extensions | Packages | Helm charts or OCI artifacts listed on Artifact Hub (Incubating) | A package is a set of Flyerbase resources. |
| Console | Console ([docs/console.md](../console.md)) | Headlamp (Kubernetes SIG UI) plugin for operators once Swarm is a resource | Read-only first: swarms and service health. |
| Crashlytics, Performance, Analytics | Not in scope | OpenTelemetry client SDKs export to the same collectors | |
| AI Logic | Not in scope | KServe (Incubating) and an AI gateway could be added behind the same edge and rules | |

Supporting cast: Cilium (Graduated) for network policy, Kyverno (Graduated) for
cluster guardrails, External Secrets Operator with OpenBao for secrets, Crossplane
(Graduated) when a resource must be provisioned outside the cluster, Karmada
(Graduated) if multi-cluster placement is needed.

---

## 6. Event model

### Envelope

Every event is a CloudEvents 1.0 record. Standard attributes plus documented extensions:

```json
{
  "specversion": "1.0",
  "id": "01JFB6Y3M0X9T7QH2K4W8ZC5RN",
  "type": "dev.flyerbase.document.v1.updated",
  "source": "//flyerbase/projects/acme/envs/prod/databases/default",
  "subject": "documents/posts/p123",
  "time": "2026-12-17T11:40:02.118Z",
  "datacontenttype": "application/json",
  "sequence": "48211",
  "partitionkey": "posts/p123",
  "traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
  "authtype": "user",
  "authid": "alice",
  "rulesetrevision": "rs-0042",
  "correlationid": "01JFB6Y2ZK8M4V0N3Q7R5T1W9A",
  "causationid": "01JFB6Y2ZK8M4V0N3Q7R5T1W9A",
  "hops": 1,
  "sensitivity": "internal",
  "data": {
    "old": { "title": "Draft", "ownerId": "alice" },
    "new": { "title": "Hello", "ownerId": "alice" },
    "updateMask": ["title"]
  }
}
```

- `sequence` is the position in the commit log and doubles as the document version.
- `authtype` and `authid` carry who caused the change, so every trigger has auth
  context without a special variant.
- `rulesetrevision` records which rules allowed the write, which makes audits and
  rule canaries explainable after the fact.
- `traceparent` continues the client's trace into every consumer.
- `correlationid`, `causationid` and `hops` record what caused what. They give
  lineage, and they let the dispatcher stop runaway chains of events triggering
  events. They are in the envelope from the first version because adding them
  later would mean rewriting history.
- `sensitivity` lets rules govern where an event may be delivered.
- Agent-related fields (`onbehalfof`, `agentrevision`, `approvalid`, `purpose`,
  `taint`) are defined in the [agents companion](agents.md).

### Event families

| Family | Types | Producer |
|---|---|---|
| Documents | `document.v1.created`, `updated`, `deleted` | Data API committer |
| Objects | `object.v1.finalized`, `deleted`, `metadataUpdated` | Storage API |
| Identity | `user.v1.created`, `deleted`, `signedIn`, `claimsChanged` | Auth API |
| Config | `config.v1.updated` | Config API |
| Rules | `ruleset.v1.released`, `decision.v1.diverged` | Rules engine |
| Deploy | `revision.v1.created`, `promoted`, `rolledBack` | Controllers |
| Topics | user-defined | Anyone with publish rights |
| Tasks and schedules | `task.v1.dispatched`, `schedule.v1.fired` | Backbone |

### Subjects and streams

Subjects encode identity so that wildcard subscriptions express path patterns directly.

```text
fb.{project}.{env}.db.{database}.doc.{collection}.{docId}[.{subcollection}.{docId}...]
fb.{project}.{env}.bucket.{bucket}.obj.{encodedPath}
fb.{project}.{env}.auth.user.{uid}
fb.{project}.{env}.topic.{name}
```

- A listener on one document subscribes to its subject. A listener on a collection
  subscribes to `...doc.posts.*`. A trigger on `posts/{id}/comments/{cid}` is
  `...doc.posts.*.comments.*`. The broker does the path matching.
- The event type is a header, not a subject token, so that a document's subject is
  stable and per-subject concurrency control works.
- One JetStream stream per database is the commit log. Other families get a stream
  per project environment. Each project environment maps to a NATS account, which
  gives tenant isolation in the backbone itself.

### Guarantees

| Property | Firebase | Flyerbase target |
|---|---|---|
| Durability | Committed in the database, then triggers fire | The append to the log is the commit |
| Delivery | At least once | At least once, with event `id` as an idempotency key and broker-side de-duplication on publish |
| Ordering | Not guaranteed | Total order per database, therefore per document |
| Replay | None | From any sequence or time. Hot tier from JetStream, older history from the object storage archive |
| Failure handling | Retry policy only | Retry with backoff, then a dead-letter stream that can be inspected and redriven |

### Write path

```mermaid
sequenceDiagram
  autonumber
  participant C as Client SDK
  participant G as Envoy Gateway
  participant D as Data API
  participant P as Rules engine
  participant L as Commit log
  participant M as Materializer
  participant S as Projection
  participant R as Realtime gateway
  participant K as Knative trigger
  participant F as Function

  C->>G: write posts/p123, ID token, app token
  G->>G: verify both JWTs, rate limit
  G->>D: forward with verified claims
  D->>S: read current document and version
  D->>P: is this write allowed?
  P-->>D: allow, ruleset revision, decision id
  D->>L: append event, expected version = current
  L-->>D: committed at sequence 48211
  D-->>C: ok, version 48211
  par projections
    L->>M: event 48211
    M->>S: upsert, applied = 48211
  and realtime
    L->>R: event 48211
    R->>R: match listeners, apply authz filter
    R-->>C: snapshot delta to other clients
  and triggers
    L->>K: event 48211
    K->>F: HTTP POST CloudEvent
    F-->>K: 2xx, or retry then dead letter
  end
```

Step 7 is the only moment that matters for correctness. If the document changed
since step 4 the append is rejected and the Data API retries or returns a conflict.
Everything after step 9 is asynchronous and can fail, lag or be replayed without
losing the write.

### Trigger routing

A `Function` resource declares its trigger. The controller compiles that into a
durable JetStream pull consumer on the source stream, whose subject filter is the
compiled path pattern, served by the Flyerbase dispatcher. The dispatcher delivers
CloudEvents in HTTP binary mode to the function's Knative Service, retries with
backoff, dead-letters to a stream that can be inspected and redriven, and enforces
the hop limit. KEDA scales it on consumer lag.

Decided in [ADR-0006](../adr/0006-trigger-dispatcher.md) after
[spike #9](../../spikes/triggers/README.md) compared it with the Knative NATS
broker. Both survived every failure test; the broker could not read the commit
log without a second copy, filtered every event for every trigger in its own pod,
and dropped first-attempt 4xx failures without a dead letter.

---

## 7. Data model and persistence

### Model

```text
Project
 └─ Environment            (prod, staging, pr-128 ...)
     └─ Database           (kind: document | tree)
         └─ Collection     (optional schema, indexes)
             └─ Document   (JSON, version = commit sequence)
                 └─ Subcollection ...
```

- Documents are JSON with typed extensions for timestamps, references, bytes and geo points.
- A collection may declare a JSON Schema and CEL validation expressions. Validation
  runs in the Data API before the authorization check. It is not part of the rules.
- Indexes are declared resources. Single-field indexes are automatic, composite
  indexes are explicit, as in Firestore.

### Log-first persistence

The commit log is the source of truth. A write is committed when its event is
appended. Query stores are projections built by consuming the log.

**Committing.** A committer validates each proposed write set against the versions
it read and appends atomically.

- Single document: append with an expected last sequence for that subject.
  JetStream rejects the publish if the document has moved on.
- Batch: atomic batch publish, available since NATS 2.12, commits all events or none.
- Transaction with read-only dependencies: each read becomes a read check
  message in the same atomic batch, carrying
  `Nats-Expected-Last-Subject-Sequence-Subject` for the document read, so the
  server rejects the batch if any document read has moved on. No committer
  lease is needed (implemented in issue #107, replacing the lease this section
  first proposed).

Every append to a database goes through its one stream leader, which caps write
throughput per database. That is acceptable for a backend-as-a-service workload
and is the same trade Firestore makes with its per-database limits. Sharding a
database across streams is the scale-out path and is deliberately deferred.
`flyerbase bench writes` measures the ceiling ([scaling](../scaling.md)).

**Reading.** The Data API reads from a projection. Each projection records the
sequence it has applied.

- Read your writes: a session carries its last commit sequence and the read waits
  until the projection has applied it. The lag is normally milliseconds.
- Strong reads: wait until the projection reaches the log's head as of request arrival.
- Stale reads: opt-in, served immediately.

**Projections.** A projection is a resource with a generation number.

| Projection | Store | Purpose |
|---|---|---|
| Primary | PostgreSQL JSONB via CloudNativePG | Queries, transactions' reads, rules lookups |
| Mongo-compatible, optional | DocumentDB extension on PostgreSQL | Mongo wire protocol endpoint |
| Search, optional | An open source search engine | Full text |
| Analytics, optional | Parquet or Iceberg tables in object storage | Warehousing without touching the serving path |

Changing an index layout, a schema or even the store engine means creating a new
generation, replaying the log into it, comparing it against the live one, and
cutting reads over. That is blue-green for data and it falls out of the design.

### Where state lives

| Tier | Durable state | Disposable? | Scale |
|---|---|---|---|
| Gateway, APIs, rules engine, realtime gateway, functions | None | Yes | Horizontal, to zero where idle |
| Commit log, hot | JetStream, replicated three ways on volumes | No, until archived | Vertical per stream, horizontal by stream |
| Commit log, cold | Compressed event segments in object storage | No. This is the record. | Object store |
| Projections | Postgres volumes, base backups and WAL in object storage | Yes. Rebuild from snapshot plus log. | Read replicas |
| Blobs, site assets, policy bundles, images | Object storage or OCI registry | No | Object store |

**Honest limit.** JetStream and Postgres still write to local volumes. Storage is
decoupled from compute in the architectural sense: nothing that serves requests
owns data that cannot be rebuilt, and the only irreplaceable bytes are in the log
archive and the object store. Physical decoupling of the hot tiers is not available
off the shelf today:

- JetStream has no object storage tier. The archiver consumer provides it at the
  platform level.
- Kafka's diskless topics proposal (KIP-1150) was accepted in March 2026, with the
  implementation still in follow-up proposals. I did not find a release that ships it.
- Neon's separated Postgres is open source, but the Kubernetes operator for
  self-hosting was described as early stage and not production ready when
  announced in August 2025. Its current state is unverified.
- SlateDB, an Apache 2.0 embedded engine that writes directly to object storage,
  is a candidate for a future object-native projection. It is a Commonhaus project,
  not CNCF.

The projection interface is where any of these would plug in later.

### Realtime and offline

The realtime gateway is a stateless WebSocket and server-sent events tier.

1. A client opens a listener with a query. The gateway asks the rules engine for a
   decision in filter form (section 8) and sends an initial snapshot from the
   projection at a known sequence.
2. It subscribes to the matching subjects from that sequence and forwards changes
   that match both the query and the authorization filter.
3. The resume token is the log sequence. A reconnecting client resumes from its
   token without a full re-read while the hot tier still holds that range.
4. On a ruleset release or token refresh the gateway re-authorizes open listeners.

The client SDK keeps a local cache and a queue of pending writes, replays the
queue on reconnect, and surfaces conflicts through the version precondition.
Whether to build this protocol or adopt an existing open source sync engine is
open decision 8.

---

## 8. Authorization model

### Shape

```mermaid
flowchart LR
  subgraph PEPs["Enforcement points"]
    GW[Gateway: coarse checks]
    DAPI[Data API]
    RT[Realtime gateway]
    SAPI[Storage API]
    FN[Function sidecar or SDK]
  end
  PDP[Rules engine]
  PAP[RuleSet resources in Git]
  BUNDLE[Signed policy bundle, OCI]
  PIP1[Projection: resource attributes]
  PIP2[OpenFGA: relationships]
  PIP3[Token: claims, app attestation]
  LOGS[Decision log stream]

  GW --> PDP
  DAPI --> PDP
  RT --> PDP
  SAPI --> PDP
  FN --> PDP
  PAP --> BUNDLE --> PDP
  PDP --> PIP1
  PDP --> PIP2
  PDP --> PIP3
  PDP --> LOGS
```

- **Policy administration** is Git. A `RuleSet` resource holds policies and a
  schema. A controller validates it, packages it as a signed OCI artifact and
  records an immutable revision.
- **Policy decision** is one stateless service. Its API follows the subject,
  action, resource, context shape of the OpenID AuthZEN Authorization API 1.0,
  plus one extension: a "plan" call that returns a residual filter instead of a
  yes or no.
- **Policy enforcement** is in the gateway for coarse checks (valid user token,
  valid app token, project and environment match, quotas) and in each product API
  for resource-level checks.
- **Policy information** comes from three places only: the verified token, the
  resource and any looked-up documents from the projection at a known sequence,
  and relationship tuples in OpenFGA.

Nothing else in the system makes an access decision. The database has no row-level
security. Functions do not get an unconditional admin bypass.

### Principals

| Principal | Identified by | Default access |
|---|---|---|
| End user | ID token from the Auth API | Only what rules allow |
| Anonymous user | Anonymous ID token | Only what rules allow |
| Unauthenticated | No token | Only what rules allow for the public |
| Function or workload | Workload identity (SPIFFE ID or service account token) | Only what its `Function` resource is granted, compiled into policies |
| Agent | Workload identity, plus an on-behalf-of token when acting for a user | The intersection of its own grant, the user's permissions and the delegated scope. See the [agents companion](agents.md). |
| Operator | Cluster identity | Explicit admin policies, always logged |

### Policy language

Recommendation: **Cedar**, with **OpenFGA** for relationship data.

A Firebase rule and its Cedar equivalent:

```text
match /databases/{db}/documents/posts/{postId} {
  allow read:   if resource.data.visibility == "public"
                || request.auth.uid == resource.data.ownerId;
  allow update: if request.auth.uid == resource.data.ownerId;
}
```

```cedar
permit (
  principal,
  action == Action::"read",
  resource in Collection::"posts"
) when { resource.visibility == "public" };

permit (
  principal is User,
  action in [Action::"read", Action::"update"],
  resource in Collection::"posts"
) when { resource.owner == principal };
```

Why Cedar:

- It was built for application authorization and covers role, attribute and
  relationship models in one language.
- Policies are validated against a schema before release, so a rule that
  references a field that cannot exist fails at deploy time.
- The language is designed to be analysable. That enables a **semantic diff**
  between two rulesets ("what does the candidate allow that the live one denies")
  and is what makes rule canaries trustworthy.
- Default deny with explicit `forbid` matches the Firebase mental model.

What Cedar costs:

- It is a CNCF Sandbox project, accepted in January 2026. The reference
  implementation is Rust. Bindings and ports for other languages vary in maturity
  (unverified in detail).
- Cedar does not fetch data during evaluation. The rules engine must work out
  which entities a request needs and load them first. Firebase's `get()` inside a
  condition has no direct equivalent, so cross-document conditions become entity
  attributes, parent relationships or OpenFGA checks.
- Partial evaluation, needed for rules-as-filters, has been an experimental
  feature. Its current status needs checking in the spike.

Where OpenFGA fits: sharing and membership ("can edit because member of a team
that owns the folder that contains the document") are graph questions. OpenFGA
answers them from tuples, and its list operations answer "which documents can this
user see" for queries. Relationship tuples are themselves written through the
event log so they stay consistent with data.

Alternatives are in decision 1 in section 16.

### Query authorization

Firebase rejects any query that is not provably within the rules. Flyerbase aims higher:

1. The API calls the rules engine's plan endpoint with the principal, the action
   and the collection, leaving the resource unknown.
2. The engine partially evaluates and returns allow, deny, or a residual condition.
3. The API translates the residual into a query predicate and intersects it with
   the client's query.

If a residual cannot be translated, the fallback is Firebase's behaviour: reject
with an explanation of which rule could not be proven.

### Rules lifecycle

| Stage | What happens |
|---|---|
| Author | Policies and schema in Git, unit tests with fixtures run in CI |
| Validate | Schema validation, then semantic diff against the live revision posted to the pull request |
| Shadow | Candidate is evaluated alongside the live ruleset on real traffic. Disagreements are emitted as `decision.v1.diverged` events. Enforcement is unchanged. |
| Canary | Candidate enforces for a cohort: a percentage, an environment, an app version or named test users |
| Promote | A release pointer moves. All engine replicas pick it up in seconds because they watch the pointer |
| Roll back | Move the pointer back |

Every decision is logged with its ruleset revision, and every committed event
carries the revision that allowed it.

---

## 9. Identity and app attestation

- **Auth API.** The only identity surface clients see. It delegates credentials,
  federation, MFA and account lifecycle to Keycloak and adds what Keycloak does not
  model directly: anonymous users that can later be upgraded, custom tokens minted
  by trusted servers, and exchange into short-lived project-scoped ID tokens with
  custom claims.
- **Tokens.** Standard OIDC ID tokens signed with rotating keys published as JWKS.
  Envoy Gateway verifies them on every request, so APIs never parse an unverified token.
- **Tenancy.** One realm per project environment. The spike measured 0.68 s per
  realm created; memory per realm at scale is the reopen condition of
  [ADR-0005](../adr/0005-keycloak-behind-auth-api.md). The Auth API itself is
  documented in [docs/auth-api.md](../auth-api.md).
- **Blocking hooks.** `beforeUserCreated` and `beforeUserSignedIn` are synchronous
  function calls from the Auth API with a strict timeout.
- **App attestation.** A small service verifies platform attestations and issues a
  short-lived app token. The gateway requires it on routes that opt in. The token's
  claims are available to rules, so a rule can require a genuine app for sensitive
  actions.

---

## 10. Functions and workloads

| Need | Mechanism |
|---|---|
| HTTP and callable functions | Knative Service routed through the gateway. Callable context (user, app) is injected as verified headers. |
| Event functions | The dispatcher delivering CloudEvents over HTTP to a Knative Service, in any language |
| Scale to zero and concurrency | Knative autoscaler. KEDA for pull-based consumers. |
| Build from source | Knative Functions CLI flow with Buildpacks, or a `Function` resource pointing at Git that a Tekton or Argo Workflows pipeline builds |
| Scheduled functions | JetStream schedule fires an event, routed like any other |
| Task queues | Work-queue stream per queue with rate, concurrency and retry settings |
| Work that runs to its end | A `BatchJob` runs as a Kubernetes Job, for up to a day ([jobs](../jobs.md)) |
| Durable workflows | Dapr Workflow (Dapr is Graduated) or Argo Workflows. Not subject to function time limits. |
| Secrets and config | External Secrets Operator, mounted per revision so a config change is a new revision |
| Data access from functions | Server SDK calling the Data API with workload identity, authorized like any principal |

Dapr is deliberately optional. It is valuable as the portable runtime inside user
functions (state, pub/sub, workflows, and a jobs API that became stable in 1.18)
but nothing in the platform's own request path depends on it.

WebAssembly functions through wasmCloud or SpinKube are a later option for
near-zero cold starts. The `Function` resource has a `runtime` field so they can
be added without changing the trigger model.

---

## 11. Storage, hosting, messaging and config in brief

**Storage API.** Buckets are resources backed by any S3 endpoint. Uploads are
resumable. Downloads use short-lived signed URLs minted after a rules check, so
bytes flow directly between client and object store. The API emits object events.
MinIO should not be the default: its community repository was archived in 2026
after binaries and features were withdrawn. Production in-cluster storage should
be Rook Ceph. Small clusters can use SeaweedFS (Apache 2.0) or Garage. Most users
will point at a cloud bucket.

**Hosting.** A `Site` has immutable `SiteRelease` manifests listing content-hashed
assets in object storage. The hosting server is stateless and resolves host and
path to an asset through the current release pointer. Preview channels are extra
pointers with their own hostnames. Rewrites route paths to functions. Certificates
come from cert-manager.

**Messaging.** Token registry and topic membership are documents in a system
database, so they inherit sync, rules and events. A send is an event. Stateless
workers fan out to provider adapters and publish delivery results as events.

**Config.** Flag sets are resources evaluated by flagd. Clients use OpenFeature
SDKs. A change is a new revision and a `config.v1.updated` event.

---

## 12. Progressive delivery

Every deployable artifact is an immutable revision behind a movable pointer or a
weighted route.

| Artifact | Revision unit | Preview | Blue-green | Canary | Shadow | Rollback |
|---|---|---|---|---|---|---|
| HTTP or callable function | Knative Revision | Tagged URL with no production traffic | Switch 100% between revisions | Traffic percentages | Gateway API request mirroring | Shift traffic back |
| Event function | Knative Revision | Replay recorded events at the tagged revision | Same switch. Event deliveries go through the same route. | Percentage of events | Second trigger delivering to the candidate with side effects disabled | Shift traffic back, redrive from the log if needed |
| Ruleset | Signed bundle | Unit tests, semantic diff | Pointer move | Cohort enforcement | Dual evaluation with divergence events | Pointer move |
| Site | Release manifest | Preview channel hostname | Pointer move | HTTPRoute weights | n/a | Pointer move |
| Data projection, index, schema | Projection generation | Query the green generation directly | Cut reads over after replay catches up | Percentage of reads | Dual read and compare | Keep the old generation until retired |
| Flags and config | Flag set revision | Targeting test users | n/a | Native percentage rollout | n/a | Previous revision |
| Platform services | Helm release | Preview environment | Argo Rollouts blue-green | Argo Rollouts canary with Gateway API weights | Mirroring | Argo Rollouts abort |

Mechanics:

- **Promotion is analysis-driven.** A rollout declares success metrics (error
  rate, latency, dead-letter rate, rule divergence rate) queried from Prometheus.
  Argo Rollouts provides this for Deployments. For Knative services the options
  are Knative's own gradual rollout, Flagger (its Knative support is unverified),
  or a small Flyerbase rollout controller that edits Knative traffic blocks. This
  is open decision 9.
- **The log makes pre-production testing real.** A candidate function or ruleset
  can be run against yesterday's actual events before it sees live traffic.
- **Coordinated releases.** A `Release` resource groups revisions of functions,
  rules, site and config that must move together, and promotes or rolls back the set.

Caveats to design for:

- Splitting events by percentage sends neighbouring events for the same document
  to different revisions. Handlers that depend on per-document ordering should use
  blue-green, or the dispatcher should split by document key rather than per event.
- Shadowing an event function doubles side effects unless the candidate runs with
  outbound calls stubbed. The function SDK needs a dry-run mode.
- A data cut-over is only reversible while the old generation is still being fed.

---

## 13. Control plane, tenancy and environments

**Resources** (API group `flyerbase.dev`, all namespaced unless noted):

| Kind | Purpose |
|---|---|
| `Project` (cluster-scoped) | Tenant boundary. Owns namespaces, a NATS account per environment, quotas. |
| `Environment` | prod, staging, or ephemeral preview. Maps to a namespace. |
| `Database`, `Collection`, `Index`, `Projection` | Data plane declarations |
| `RuleSet`, `RuleRelease` | Authorization artifacts and their pointers |
| `Function`, `Queue`, `Schedule`, `Topic` | Compute and messaging |
| `Bucket` | Object storage binding |
| `Site`, `SiteRelease` | Hosting |
| `AuthConfig`, `AppAttestation` | Identity settings |
| `Release` | Coordinated promotion of a set of revisions |
| `Contract` | One declaration of a data product that generates its collection, indexes, events, serving surfaces and rule bindings |
| `Agent`, `Model`, `Swarm` | Agent workloads, model bindings and shared coordination spaces. See the [agents companion](agents.md). |

Flag sets reuse the OpenFeature operator's resource rather than inventing one.

**Delivery.** A project is a Git directory of these resources. Argo CD or Flux
applies it. Operators reconcile. The CLI is a convenience that writes the same
resources. Nothing is deployed by pushing state past the API server.

**Isolation.** Namespace per environment, network policies, resource quotas,
NATS accounts, a realm per environment, and admission policies as guardrails.
Stronger isolation through virtual clusters is possible later without changing
the resource model.

**Preview environments.** A pull request creates an `Environment`. The data
projection is seeded from a snapshot and the log from a chosen sequence. The
environment is deleted on merge. This is the backend equivalent of a hosting
preview channel.

**Local development.** The same charts on a `kind` or `k3d` cluster. There is no
separate emulator to drift from production.

---

## 14. Observability

- OpenTelemetry SDKs in every service and in the client SDKs. Trace context rides
  in the CloudEvents `traceparent` extension, so one trace covers client call,
  gateway, rules decision, commit, projection, trigger delivery and function.
- Metrics in Prometheus format. The same metrics drive rollout analysis.
- Decision logs and dead-letter events are streams, so they can trigger functions.
- CloudNativePG 1.31 exports logs over OTLP natively, which keeps the pipeline uniform.

---

## 15. Tradeoffs

| Choice | What we gain | What we pay |
|---|---|---|
| Log-first persistence | Replay, ordering, rebuildable stores, blue-green data, a single integration point | Read-your-writes needs a sequence barrier. Unique constraints and query-conditional writes need the committer. More moving parts than "Postgres plus triggers". |
| Single committer per database | Simple, correct transactions | A write throughput ceiling per database until sharding exists |
| NATS over Kafka | Lighter to run, subjects map to document paths, WebSocket and MQTT built in, accounts for tenancy, schedules and work queues built in | No object storage tiering. Smaller connector ecosystem. The Knative NATS broker is alpha. |
| Cedar over OPA | Purpose-built, schema validated, analysable for safe rollouts | Sandbox maturity, no in-policy data fetching, partial evaluation maturity to confirm |
| Separate OpenFGA for relationships | Natural sharing model, list queries | A second authorization datastore to keep consistent |
| Keycloak | CNCF, complete protocol coverage, Apache 2.0 | Heavy JVM footprint, needs a facade for anonymous and custom tokens |
| Knative for functions | Revisions and traffic splitting for free, scale to zero, CloudEvents native | Another large control plane to operate. Requires recent Kubernetes (1.22 needs 1.34 or later). |
| Bring-your-own object store | No lock-in to a store whose licence may change | No single default to document and test |
| Own Data API and SDKs | Fits the event model exactly | The largest build effort and the hardest to get right, especially offline sync |
| Not wire compatible with Firebase | Freedom to fix Firebase's gaps | No drop-in migration |

Overall risk: this is a lot of infrastructure. The mitigation is strict layering
so that a minimal install (gateway, Auth API, Data API, NATS, one Postgres, rules
engine, Knative) is useful on its own, and everything else is additive.

---

## 16. Decisions

Ordered by how much they change the build. Each decision, once made, is recorded
as an ADR in [`docs/adr/`](../adr/README.md).

### Decided on 2026-12-17

Decisions 1 to 3 are confirmed as recommended. The alternatives stay on record,
and the spikes still run in phase 0, now as validation with a stated condition for
reopening the decision rather than as a choice between options.

**1. Authorization language.** Decided: Cedar plus OpenFGA
([ADR-0001](../adr/0001-cedar-plus-openfga.md)).

- Alternative A: OPA with Rego. Graduated, the most mature, partial evaluation is
  long established. Rego is harder for application developers than Firebase rules.
  Its creators moved from Styra to Apple in August 2025 with governance and
  licence stated as unchanged.
- Alternative B: a CEL-native engine with Firebase-like syntax. Closest to the
  Firebase experience and CEL is already the expression language of Kubernetes
  admission policy. It means owning a language and its tooling.
- Validate by: writing ten representative rules (owner-only, role claim,
  shared-with, cross-document lookup, field-level write limits, public read,
  storage path rule, query constraint, app-attested action, time-boxed access) in
  Cedar. Reopen if cross-document rules or query filters cannot be expressed
  without contortions.

**2. Log-first or store-first.** Decided: log-first
([ADR-0002](../adr/0002-log-first-persistence.md)).

- Alternative: commit to Postgres and derive events from its write-ahead log with
  an outbox. Simpler transactions and queries, weaker replay and decoupling.
- Validate by: a spike of the commit path measuring commit latency, read-your-writes
  latency and behaviour under committer failover. Reopen if p99 commit to readable
  exceeds roughly 50 ms on modest hardware.

**3. NATS or Kafka.** Decided: NATS JetStream
([ADR-0003](../adr/0003-nats-jetstream-backbone.md)).

- Alternative: Kafka through Strimzi, with tiered storage today and diskless
  topics when they ship.
- Validate by: the same spike as decision 2. Reopen if long retention in the hot
  tier turns out to matter more than operational weight.

**11. Project basics.** Decided on 2026-12-17 (issue #3,
[ADR-0004](../adr/0004-project-basics.md)): Go (module
`github.com/ns-consult/flyerbase`, toolchain pinned in `go.mod`), Apache 2.0,
Kubernetes API group `flyerbase.dev` starting at `v1alpha1`, and the top-level
layout `cmd/`, `internal/`, `api/`, `deploy/`, `spikes/`, `docs/` described in the
README. The `flyerbase.dev` domain did not resolve when checked, so it should be
registered to keep the API group under the project's control.

**4. Knative Eventing or a thin dispatcher for triggers.** Decided on 2026-12-17
after spike #9 ([ADR-0006](../adr/0006-trigger-dispatcher.md)): a thin dispatcher
on JetStream consumers, scaled by KEDA, delivering to Knative Services. This
reverses the earlier recommendation of Knative Eventing. Reopen if the Knative
NATS broker can consume an existing stream with per-trigger subject filters and
dead-letters non-retriable failures.

**5. Keycloak or Ory.** Decided after the spike (#16): Keycloak, behind a
provider-neutral Auth API that owns anonymous users, blocking hooks, identity
events and token exchange ([ADR-0005](../adr/0005-keycloak-behind-auth-api.md),
[spike](../../spikes/identity/README.md)). Ory Kratos had the better blocking hook
but is single tenant in open source and needs Hydra for OIDC tokens. Zitadel's
core moved to AGPL in 2025.

**6. Projection store.** Decided on 2026-12-17 (#68,
[ADR-0009](../adr/0009-projection-store-postgres-jsonb.md)): plain PostgreSQL
JSONB on CloudNativePG. Reopen if indexed queries on JSONB miss latency targets
that typed columns would meet, or if the Mongo wire protocol is in demand.

**8. Build or adopt the sync protocol.** Decided on 2026-12-17 (#68,
[ADR-0010](../adr/0010-sync-protocol.md)): build a thin protocol in the realtime
gateway, with the log sequence as the resume token. Electric follows Postgres
replication, which would tie cursors to a projection generation. Reopen if a sync
engine can follow a JetStream stream as its change source.

**9. Rollout controller for Knative services.** Decided on 2026-12-17 (#72,
[ADR-0011](../adr/0011-rollout-engine.md)): one small Flyerbase rollout engine
with a router per artifact kind (rulesets, Knative functions, dispatcher, agent
sessions) and PromQL checks. Flagger's Knative provider splits only per HTTP
request and cannot route rulesets or pin agent sessions. Argo Rollouts stays the
choice for platform Deployments. Reopen if Flagger or Argo Rollouts gains
pluggable keyed routing for non-HTTP targets.

### Still open

**7. Default in-cluster object store** for the quick-start: SeaweedFS or Garage.
Needs a licence check (Garage is AGPL, unverified here) and a soak test.

**10. Realtime Database compatibility.** A separate tree-shaped database kind, or
just presence and disconnect hooks on the document model.

---

## 17. Suggested phases

| Phase | Outcome |
|---|---|
| 0. Spikes | Rule language bake-off. Commit path on JetStream. Knative trigger path on NATS. |
| 1. Walking skeleton | Event envelope including causality fields. Gateway, Auth API on Keycloak, single-document CRUD through the log into Postgres, rules engine enforcing, one document trigger invoking one function, all traced. |
| 2. Database | Queries and indexes, batches and transactions, realtime listeners, web SDK with offline cache. |
| 3. Safe change | Revisions and rollouts for functions and rules, shadow evaluation, preview environments, projection generations. |
| 4. Breadth | Storage, hosting, queues and schedules, config, messaging, app attestation. |
| 5. Agents | Agent principal and delegation, event-step runtime, tools over MCP, model gateway, sandboxes, budgets, evaluation-gated rollouts. Depends on phase 3. |
| F. Firestore compatibility | A Firestore-compatible endpoint (gRPC, REST, WebChannel) so unchanged Firebase SDKs work, Firestore write semantics and value types in the Data API, Firebase ID tokens, a Security Rules to Cedar translator. Added 2026-12-23 after the spike in `spikes/firestore-compat`. |
| 6. Scale | Database sharding, multi-cluster, WebAssembly runtime, object-native projection, cross-project sharing. |

---

## 18. Sources

Checked on 2026-12-17.

Firebase

- Product catalogue: <https://firebase.google.com/products-build>
- Cloud Functions generations compared: <https://firebase.google.com/docs/functions/version-comparison>
- Firestore triggers and their limitations: <https://firebase.google.com/docs/firestore/extend-with-functions-2nd-gen>
- Managing and deploying Security Rules: <https://firebase.google.com/docs/rules/manage-deploy>
- Environments guidance: <https://firebase.google.com/docs/projects/dev-workflows/overview-environments>
- Traffic splitting for 2nd gen functions via Cloud Run: <https://codelabs.developers.google.com/codelabs/revisions-2nd-gen-cloud-functions-traffic-splitting-gradual-rollout-rollbacks>
- Cloud Next 2026 announcements: <https://firebase.blog/posts/2026/04/Cloud-Next-2026-announcements>

CNCF and project maturity

- Graduated and incubating project list: <https://www.cncf.io/projects/>
- Knative graduation: <https://www.cncf.io/announcements/2025/10/08/cloud-native-computing-foundation-announces-knatives-graduation/>
- Knative 1.22 release notes: <https://knative.dev/blog/releases/announcing-knative-v1-22-release/>
- NATS graduation coverage: <https://cloudnativenow.com/uncategorized/cncf-graduates-nats-messaging-and-streaming-project/>
- NATS 2.12 and 2.14 features: <https://docs.nats.io/release-notes/whats_new/whats_new_212> and <https://docs.nats.io/release-notes/whats_new/whats_new_214>
- Kafka diskless topics accepted: <https://aiven.io/blog/kip-1150-accepted-and-the-road-ahead>
- CloudNativePG 1.31 and incubation: <https://www.postgresql.org/about/news/cloudnativepg-1310-and-1303-released-3480/>
- OpenFGA incubation: <https://www.cncf.io/blog/2025/11/11/openfga-becomes-a-cncf-incubating-project/>
- Cedar joins the CNCF Sandbox: <https://www.infoq.com/news/2026/01/cedar-joins-cncf-sandbox>
- OPA maintainers' note: <https://openpolicyagent.org/blog/note-from-teemu-tim-and-torin-to-the-open-policy-agent-community-2dbbfe494371>
- AuthZEN Authorization API 1.0: <https://openid.net/specs/authorization-api-1_0-final.html>
- Dapr 1.18: <https://blog.dapr.io/posts/2026/06/10/dapr-v1.18-is-now-available/>
- Envoy Gateway 1.7: <https://gateway.envoyproxy.io/news/releases/v1.7/>
- Buildpacks graduation: <https://www.cncf.io/announcements/2026/08/11/cncf-announces-graduation-of-cloud-native-buildpacks/>

Storage and data

- MinIO community edition status: <https://glukhov.org/data-infrastructure/object-storage/minio-dead/>
- DocumentDB 1.0: <https://infoq.com/news/2026/11/mongodb-compatible-documentdb>
- Neon operator announcement: <https://news.lavx.hu/article/molnett-unveils-neon-operator-self-host-neon-s-serverless-postgres-on-your-kubernetes-cluster>
- SlateDB joins Commonhaus: <https://github.com/commonhaus/foundation/discussions/213>
- Identity provider licences compared: <https://skycloak.io/blog/open-source-authentication-comparison-2026/>

Not checked against a current source, stated from general knowledge: the Firebase
Authentication, Hosting, Cloud Messaging, Remote Config and App Check behaviours in
section 3, the non-Firestore rows of the trigger table, the CNCF Sandbox status of
SpinKube, and the details of Flagger, Argo Rollouts and External Secrets Operator.
