<p align="center">
  <img src="docs/assets/brand/banner.png" alt="Flyerbase. Event-driven backend. Open source. Kubernetes native." width="100%">
</p>

<p align="center">
  <strong>The AI native backend your agents can build on and run inside. Open source, event-driven and running on your own Kubernetes.</strong>
</p>

<p align="center">
  <img alt="Status: early development" src="https://img.shields.io/badge/status-early%20development-orange">
  <img alt="Runs on Kubernetes" src="https://img.shields.io/badge/runs%20on-Kubernetes-326CE5?logo=kubernetes&logoColor=white">
  <img alt="Built on CNCF projects" src="https://img.shields.io/badge/built%20on-CNCF-0086FF?logo=cncf&logoColor=white">
  <img alt="Event backbone: NATS JetStream" src="https://img.shields.io/badge/events-NATS%20JetStream-27AAE1?logo=natsdotio&logoColor=white">
  <img alt="Event format: CloudEvents" src="https://img.shields.io/badge/format-CloudEvents-5B2C83">
  <img alt="Functions: Knative" src="https://img.shields.io/badge/functions-Knative-0865AD?logo=knative&logoColor=white">
  <img alt="Rules: Cedar" src="https://img.shields.io/badge/rules-Cedar-2E7D32">
  <a href="https://nickstoddart.com"><img alt="Built by Nick Stoddart" src="https://img.shields.io/badge/built%20by-Nick%20Stoddart-3B2BB5"></a>
</p>

<p align="center">
  <a href="https://flyer-base.com/">Website</a> ·
  <a href="docs/quickstart.md">Quickstart</a> ·
  <a href="docs/architecture/spec.md">Architecture spec</a> ·
  <a href="docs/architecture/agents.md">Agents and swarms</a> ·
  <a href="#roadmap">Roadmap</a> ·
  <a href="https://nickstoddart.com">Work with the author</a>
</p>

---

## Why Flyerbase

Firebase made backends feel easy: documents, realtime listeners, functions that fire
on change and security rules that live outside your code. Flyerbase keeps that
experience and fixes what Firebase can't, because it is built differently underneath.

- **AI native.** Agents are first-class users under the same rules as the people
  they act for. Every API and event has a machine-readable contract (OpenAPI,
  AsyncAPI, JSON Schema), tools are reached over MCP with a rules decision before
  every call, and semantic search returns only what the caller may see.
- **Events first.** Every write is a durable, ordered, replayable event. Triggers,
  realtime listeners, indexes, audit and replication all consume the same log.
- **Storage decoupled from compute.** Durable state lives in the log and in object
  storage. Everything that serves requests is stateless or rebuildable.
- **Rules you can ship safely.** Authorization is a separate, versioned artifact
  (Cedar policies, OpenFGA relationships) with shadow evaluation, canary and instant
  rollback.
- **Blue-green everything.** Functions, rules and even data shape roll out as
  revisions with preview URLs and weighted traffic.
- **Built for agents.** An agent is an event consumer with an identity, so agent
  swarms get delegated authority, budgets and full audit from the same backbone.
- **Yours to run.** Open protocols at every seam, assembled from CNCF projects, on
  any conformant cluster from a laptop to multi-region.

## What's inside

| Concern | Built on |
|---|---|
| Event envelope and backbone | CloudEvents, NATS JetStream |
| Triggers and functions | Knative Eventing, Knative Serving, Buildpacks |
| Query projections | PostgreSQL via CloudNativePG |
| Authorization | Cedar behind an AuthZEN-shaped decision API, OpenFGA |
| Identity | Keycloak |
| Edge and progressive delivery | Envoy Gateway, Gateway API, Argo Rollouts |
| Flags and remote config | OpenFeature, flagd |
| Control plane | Kubernetes CRDs and operators, delivered by GitOps |
| Observability | OpenTelemetry, Prometheus |

The full reasoning, alternatives and trade-offs are in the
[architecture spec](docs/architecture/spec.md). How agents and swarms fit is in the
[agents companion](docs/architecture/agents.md).

## Roadmap

Flyerbase is pre-alpha. Phases 0 to 4 and the Firebase
migration tooling are done, and phase 5 and Firestore compatibility are in progress. Current status is on
[flyer-base.com](https://flyer-base.com/#progress).

| Phase | Outcome |
|---|---|
| 0. Spikes | Rules language bake-off, commit path on JetStream, Knative triggers on NATS |
| 1. Walking skeleton | One document write through the log into Postgres, rules enforced, one trigger firing one function, all traced |
| 2. Database | Queries, indexes, transactions, realtime listeners, web SDK with offline cache |
| 3. Safe change | Revisions and rollouts for functions and rules, preview environments |
| 4. Breadth | Storage, hosting, queues, schedules, config, messaging |
| 5. Agents | Agent principals, delegation, tools over MCP, model gateway, budgets |
| F. Firestore compatibility | Unchanged Firebase SDKs talk to Flyerbase, with only the SDK's host setting changed ([epic #327](https://github.com/ns-consult/flyerbase/issues/327)) |
| 6. Scale | Sharding, multi-cluster, WebAssembly runtime |

## Security: tested by every major new model (coming soon)

Flyerbase is open source, and its maintainers test its security with each major
new AI model as it is released. The model works only on our own code, against an
install we create for the test. What it finds, we fix, so everyone who runs
Flyerbase gets a safer framework.

1. **A fresh install of our own.** We stand up a throwaway Flyerbase install for
   the test, never a live one and never anyone else's system, and plant canary
   records that nobody should be able to reach.
2. **Agents on the new model test its defences.** A lead agent divides up the
   surface. Workers read the public source and try to get past the rules over the
   API and reach the canaries.
3. **Verified, published, fixed.** A finding counts only if a separate verifier
   repeats it on a second fresh install. It is published as a
   [public issue](https://github.com/ns-consult/flyerbase/issues?q=label%3Aredteam)
   when confirmed, then fixed and kept as a test that every later build replays.

This is a commitment, not yet a track record, and no run has produced a result
yet. The obstacle right now: the major models we have tried decline to send
requests that cross a security boundary on a running system, even on our own
throwaway install and even when it is framed as a defensive review. That is a
sensible safeguard, and we are working on a way to run this that fits within it.
When the first run produces a result, its model and date will be listed here. To report a problem yourself, see
[SECURITY.md](SECURITY.md).

## Repository layout

| Path | What lives there |
|---|---|
| `cmd/` | One directory per binary (services, controllers, the CLI) |
| `internal/` | Go packages private to this module |
| `api/` | Kubernetes API types, group `flyerbase.dev`, starting at `v1alpha1` |
| `deploy/` | Helm charts, manifests, the Argo CD app-of-apps and the local kind config |
| `spikes/` | Phase 0 experiments, kept for their verdicts and reruns |
| `docs/` | Architecture spec, ADRs and developer guides |

Go module `github.com/ns-consult/flyerbase`, licensed under [Apache 2.0](LICENSE).
See [CONTRIBUTING.md](CONTRIBUTING.md) to get started.

## Sponsors

<a href="https://nickstoddart.com"><img src="website/static/images/sponsors/nickstoddart.png" alt="Nick Stoddart Consulting" width="96" align="left"></a>

**Top sponsor: [Nick Stoddart Consulting](https://nickstoddart.com).** Boutique
consulting for companies navigating Software 2.0: custom software, production AI,
and teams that direct AI agents.
<br clear="left">

## About

<img src="docs/assets/brand/logo.png" alt="Flyerbase logo" width="72" align="left">

Flyerbase is designed and maintained by [Nick Stoddart](https://nickstoddart.com), a
hands-on CTO and consultant who builds cloud platforms and production AI systems. If
you want help putting event-driven platforms or AI agents to work in your company,
[book a consultation at nickstoddart.com](https://nickstoddart.com).
<br clear="left">

<sub>Logo and banner generated with Google Gemini. Kubernetes, CNCF, NATS, Knative and
the other names above are trademarks of their respective owners; Flyerbase is an
independent project and is not affiliated with or endorsed by them or by Google
Firebase.</sub>
