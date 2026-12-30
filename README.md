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
  <a href="https://flyer-base.com/start/">Try it with one prompt</a> ·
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

Flyerbase is pre-alpha. Phases 0 to 4, the Firebase migration tooling and
Firestore compatibility are done. Phase 5 (shared problems) and the trust work
are in progress. In phase 6, sharding and
cross-project sharing are built, multi-cluster is a design only and the
WebAssembly runtime is parked. What is done, in progress, in the backlog and
parked is on the [roadmap page](https://flyer-base.com/roadmap/).

| Phase | Outcome |
|---|---|
| 0. Spikes | Rules language bake-off, commit path on JetStream, Knative triggers on NATS |
| 1. Walking skeleton | One document write through the log into Postgres, rules enforced, one trigger firing one function, all traced |
| 2. Database | Queries, indexes, transactions, realtime listeners, web SDK with offline cache |
| 3. Safe change | Revisions and rollouts for functions and rules, preview environments |
| 4. Breadth | Storage, hosting, queues, schedules, config, messaging |
| 5. Agents | Agent principals, delegation, tools over MCP, model gateway, budgets |
| F. Firestore compatibility | Unchanged Firebase SDKs talk to Flyerbase, with only the SDK's host setting changed ([epic #327](https://github.com/ns-consult/flyerbase/issues/327)) |
| 6. Scale | Sharding, cross-project sharing, multi-cluster, WebAssembly runtime |
| T. Trust | Fault and upgrade tests, signed images and rulesets, known attacks replayed on every build, erasure of personal data |

## Security: tested on every build

Flyerbase is open source, and every build replays known boundary attacks against
its access rules. Next, we want each major new AI model to review those rules as
it is released. Both run only on our own code, against an install we create for
the test. What they find, we fix, so everyone who runs Flyerbase gets a
safer framework.

1. **Every build re-tests the rules.** Each build stands up a throwaway install,
   plants a marker and replays the known attacks: reading or deleting another
   user's document, publishing your own without approval, and forging who owns an
   event. If a rule stops holding, the build fails.
2. **Each new model reviews them (coming soon).** When a major new model is
   released, we ask it to review those rules on a throwaway install of our own,
   never a live one and never anyone else's system, and to demonstrate any gap it
   finds.
3. **Verified, published, fixed.** A gap counts only if a separate verifier
   repeats it on a second fresh install. It is published as a
   [public issue](https://github.com/ns-consult/flyerbase/issues?q=label%3Aredteam)
   when confirmed, then fixed and added to the attacks that every build replays.

The every-build tests run today. The model review is a commitment, not yet a track
record, and it has not produced a result yet. The obstacle right now: the major
models we have tried decline to send requests that cross a security boundary on a
running system, even on our own throwaway install and even when it is framed as a
defensive review. That is a sensible safeguard, and we are working on a way to run
the review that fits within it. When a review produces a result, its model and
date will be listed here. See [docs/redteam.md](docs/redteam.md) for how both
parts work. To report a problem yourself, see [SECURITY.md](SECURITY.md).

If you are audited, [Security controls](docs/security-controls.md) says for each common
control what Flyerbase does, what you have to add, and what you can show.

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
Work gets in through a swarm of agents: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Help

One person maintains Flyerbase and does their best, with no promised times.
[Who maintains Flyerbase, and how to get help](docs/support.md) says where to ask, which
bugs come first, how a fix from outside gets in, and what you can do yourself.
[What stays compatible](docs/compatibility.md) and [SECURITY.md](SECURITY.md) say what
to expect of a release.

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
