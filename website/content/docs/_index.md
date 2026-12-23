---
title: Documentation
linkTitle: Docs
weight: 1
---

Flyerbase is an open source, event-driven application platform built for AI
agents to build on and run inside. It covers what Firebase covers, runs entirely
on Kubernetes, and is assembled from CNCF and other open source projects.

{{% alert title="Early development" color="warning" %}}
Flyerbase is pre-alpha and APIs will change. Current status is on the
[roadmap page](/roadmap/), and the work is tracked on
[GitHub](https://github.com/ns-consult/flyerbase/issues).
{{% /alert %}}

## Where to start

- **[Getting started](getting-started/)**: bring up a local cluster with
  `make dev-up` and build the services.
- **[Guides](guides/)**: how each running service works (events, the Data API,
  rules, auth, storage, the edge and observability).
- **[Architecture](architecture/)**: the full platform spec, and how agents and
  agent swarms fit on the same event backbone.
- **[Decisions](adr/)**: every architecture decision record, with the
  alternatives considered.

These pages are rendered from the `docs/` folder of the repository, so they
always match the code on `main`.
