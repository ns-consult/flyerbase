---
title: Getting started
description: Build your first app with the quickstart, or run the whole platform on your laptop.
weight: 10
---

**To try Flyerbase, paste [one prompt](/start/) into your coding tool.** To build an
app by hand, start with the [quickstart](../guides/quickstart/). It
runs Flyerbase's emulator with nothing installed but Go, and gets you from a
clone to documents written with curl, the Go SDK, the web SDK and an
unchanged Firebase app in a few minutes.

This page runs the whole platform instead, for working on Flyerbase itself
or trying functions, agents and the rest on Kubernetes.

## The platform on your laptop

Flyerbase develops against a local [kind](https://kind.sigs.k8s.io/) cluster
that runs the same platform pieces as production: NATS JetStream, Knative
Serving, CloudNativePG and cert-manager.

### Prerequisites

- Docker with at least 4 CPUs and 8 GB of memory. On macOS use Docker Desktop or
  [colima](https://github.com/abiosoft/colima).
- `bash`, `curl`, `make`.
- Go, for building the services. `go.mod` pins the toolchain, and any Go 1.21 or
  newer downloads it for you.

### Bring up the platform

```sh
git clone https://github.com/ns-consult/flyerbase.git
cd flyerbase
make dev-up      # about 5 minutes the first time
```

`make dev-up` downloads pinned copies of `kind`, `kubectl` and `helm` into
`.dev/bin` and writes its kubeconfig to `.dev/kubeconfig`, so it never touches
your `~/.kube/config`:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig PATH=$PWD/.dev/bin:$PATH
kubectl get pods -A
```

It is safe to re-run, and `make dev-down` deletes the cluster.

### Build and test the services

```sh
make build test lint
```

That builds every binary in `cmd/` (the Data, Rules, Auth and Storage APIs and
the `flyerbase` CLI) and runs the same checks as CI.

## Next steps

- [Local development cluster](../guides/dev/) covers what is installed and how to
  troubleshoot it.
- [Events](../guides/events/) explains the CloudEvents envelope every write
  produces.
- [The architecture spec](../architecture/spec/) explains why the platform is
  built this way.
- [flyerbase-infra](https://github.com/ns-consult/flyerbase-infra) holds the
  OpenTofu that provisions a production cluster on Google Cloud: GKE, Workload
  Identity and the Argo CD bootstrap that syncs this repository.
