---
title: Documentation
linkTitle: Docs
weight: 1
---

Flyerbase is an open source, event-driven application platform with the
developer experience of Firebase. It runs entirely on Kubernetes and is assembled
from CNCF and other open source projects.

{{% alert title="Early development" color="warning" %}}
Phase 0 spikes are done and the phase 1 walking skeleton is being built. APIs
will change. Follow progress on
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
