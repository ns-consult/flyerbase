---
title: Getting started
description: Run the Flyerbase platform on your laptop in one command.
weight: 10
---

Flyerbase develops against a local [kind](https://kind.sigs.k8s.io/) cluster
that runs the same platform pieces as production: NATS JetStream, Knative
Serving, CloudNativePG and cert-manager.

## Prerequisites

- Docker with at least 4 CPUs and 8 GB of memory. On macOS use Docker Desktop or
  [colima](https://github.com/abiosoft/colima).
- `bash`, `curl`, `make`.
- Go, for building the services. `go.mod` pins the toolchain, and any Go 1.21 or
  newer downloads it for you.

## Bring up the platform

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

## Build and test the services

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
