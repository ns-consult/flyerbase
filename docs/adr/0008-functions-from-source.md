# ADR-0008: Deploy functions from source with Cloud Native Buildpacks, run them on Knative Serving

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Nick Stoddart ("Add it and knative serving", 2026-12-17) |
| Issue | #18, #56 |

## Context

[ADR-0006](0006-trigger-dispatcher.md) replaced Knative Eventing with a thin
JetStream dispatcher but kept Knative Serving to run functions. Functions must
work in several languages (Go, TypeScript and Python first), and deploying
one should be as simple as `firebase deploy`: push source, get a running
revision, with no Dockerfile.

## Decision

- **Knative Serving is the long-term function runtime.** It provides scale to
  zero, immutable revisions, and traffic splitting for blue-green and canary
  rollouts, which Firebase does not offer.
- **Cloud Native Buildpacks** (CNCF) turn source into images. A Flyerbase
  buildpack, layered on a stock builder, adds the CloudEvents handler wrapper
  for each language, so a user writes only a handler function.
- **Every build becomes a new Knative revision**, pinned by image digest.
  Rollouts move traffic between revisions; a build never changes a running
  revision.
- **The function contract stays plain CloudEvents 1.0 over HTTP** (binary
  mode). A user can always bring a prebuilt image instead of source, and the
  runtime can change (KEDA with plain Deployments, wasmCloud) without anyone
  rewriting their functions.
- **Builds run in-cluster.** The default is the CNB lifecycle (`creator`) in
  a Kubernetes Job that the function controller creates, which adds no
  dependency beyond the lifecycle image. Tekton's `buildpacks` catalog task
  is the fallback if builds need pipelines (tests, signing, promotion).
  #56 settles the choice with a spike.

## Alternatives considered

- **kpack.** Buildpacks-native Kubernetes builds with automatic rebasing on
  new base images, but its activity has slowed (last commit August 2026, now
  under `buildpacks-community`). It is kept as an option if rebasing becomes
  important.
- **Dockerfiles only.** Simple, but every user has to maintain them, and the
  CloudEvents wrapper would be copied into every project.
- **Knative Functions (`func`).** Its templates and buildpacks are close to
  what we need, but it assumes Knative Eventing and its own CLI workflow.
- **Plain Deployments with KEDA.** No revisions or traffic splitting without
  building them ourselves.

## Consequences

- The `Function` CRD (#18) accepts either `image` or `source` (a git ref or
  an uploaded archive), and records the built digest in its status.
- Knative Serving's networking layer (Kourier today) and cold starts remain
  costs; minimum scale per function can hide cold starts where they matter.
- The cluster needs a registry for built images: Artifact Registry on GKE and
  a local registry in kind.
- The Go, TypeScript and Python handler wrappers become one buildpack each,
  versioned with Flyerbase.

## Reopen condition

Cold starts or Knative's networking layer prove too costly for agent or event
workloads in the flyer triage demo (#39), or the chosen build runner cannot
build all three languages reliably in the #56 spike.
