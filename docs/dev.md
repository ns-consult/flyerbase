# Local development cluster

One command brings up a kind cluster with the platform Flyerbase runs on:
cert-manager, Knative Serving (with Kourier) and Eventing, NATS with JetStream,
and the CloudNativePG operator.

To test an app against Flyerbase you don't need it:
[the whole stack also runs on one machine](local-stack.md) without a cluster.

```sh
make dev-up      # create the cluster and install everything (about 5 minutes the first time)
make e2e         # install Flyerbase on it and test the walking skeleton end to end
make dev-down    # delete it
```

`make e2e` ([`hack/e2e.sh`](../hack/e2e.sh)) builds the platform images, loads
them into kind, installs the Function controller and the
[`flyerbase-env` chart](../deploy/charts/flyerbase-env/README.md), and checks
that an anonymous user can sign in, write a document and read it back, that a
function's trigger fires, and that the write left a trace in Jaeger.

The images need no cluster, so they can be built while it comes up, as CI does:

```sh
make -j2 dev-up e2e-images && SKIP_BUILD=1 make e2e
```

Every version, including the Kubernetes node image, is pinned in
[`deploy/dev/versions.env`](../deploy/dev/versions.env). `dev-up` downloads the
pinned `kind`, `kubectl` and `helm` into `.dev/bin` and writes the kubeconfig to
`.dev/kubeconfig`, so it never touches your `~/.kube/config`:

```sh
export KUBECONFIG=$PWD/.dev/kubeconfig PATH=$PWD/.dev/bin:$PATH
kubectl get pods -A
```

[What an install runs, and which versions](versions.md) says what else than these you may run,
and how they are kept current.

`make dev-up` is safe to re-run. It reuses an existing cluster and upgrades
what is installed.

## Upgrade test

`make upgrade FROM=<git ref>` ([`hack/upgrade.sh`](../hack/upgrade.sh))
checks that upgrading a running env keeps its data. It builds the services and
chart of `FROM` (a release tag, a branch or a SHA) in a git worktree,
installs them, signs in, writes documents (with an update and a delete) and a
storage object, then runs `helm upgrade` to this checkout. After the upgrade
the old access token and refresh token must still work, every document must
come back with the same data and version, the deleted one must stay deleted,
the object must have the same checksum, and new writes, queries and realtime
listeners must work. It uses the same namespace as `make e2e`, so run it on a
fresh cluster:

```sh
make dev-up && make upgrade FROM=origin/main
```

The `upgrade` workflow runs it on pull requests that touch the chart or the
data path (upgrading from the base branch) and every night (from the latest
`v*` tag, or from main a week ago until there are tags).

## Requirements

- Docker. On macOS use Docker Desktop or [colima](https://github.com/abiosoft/colima);
  on Linux use Docker Engine. Give it at least 4 CPUs and 8 GB of memory, because
  the cluster has one control-plane node and three workers.
- `bash`, `curl`, `make`.

On colima:

```sh
colima start --cpu 4 --memory 8 --disk 60
```

On Linux, many workers can exhaust inotify limits. If pods crash with "too many
open files":

```sh
sudo sysctl fs.inotify.max_user_watches=524288 fs.inotify.max_user_instances=512
```

## What is installed

| Component | Namespace | Notes |
|---|---|---|
| cert-manager | `cert-manager` | Webhook certificates for later components |
| Knative Serving | `knative-serving` | Kourier ingress, domain `127.0.0.1.sslip.io` |
| Kourier | `kourier-system` | NodePorts 30080 and 30443, mapped to `localhost:8080` and `8443` |
| Knative Eventing | `knative-eventing` | Core only. Triggers use the Flyerbase dispatcher, not a Knative broker ([ADR-0006](adr/0006-trigger-dispatcher.md)) |
| NATS | `nats` | Three servers, JetStream on file storage, plus `nats-box` |
| CloudNativePG | `cnpg-system` | Operator only. Databases are created by Flyerbase (#13) |

A Knative service named `hello` in namespace `default` answers on
`http://hello.default.127.0.0.1.sslip.io:8080`.

Talk to JetStream from inside the cluster:

```sh
kubectl -n nats exec -it deploy/nats-box -- nats stream ls
kubectl -n nats exec -it deploy/nats-box -- nats server report jetstream
```

From your machine: `kubectl -n nats port-forward svc/nats 4222` and connect to
`nats://localhost:4222`.

`NATS_TLS=1 make dev-up` makes a cluster whose NATS takes TLS connections only
([Encryption in transit](encryption.md)), as CI does. Set it for `make e2e` and
`make demo` too.

## Relation to flyerbase-infra

[flyerbase-infra](https://github.com/ns-consult/flyerbase-infra) creates the same
cluster with OpenTofu (`envs/local`) and installs Argo CD, which will sync the
platform from this repo's `deploy/argocd` (#20). The two are kept in step:

- Same cluster name (`flyerbase`), same host ports (8080, 8443) and the same node
  layout ([`deploy/kind/cluster.yaml`](../deploy/kind/cluster.yaml) mirrors
  `modules/kind-cluster`).
- The node image in `versions.env` should match the infra module's `node_image`.

So the two paths are interchangeable: if a `flyerbase` kind cluster already
exists, from either path, `make dev-up` installs onto it instead of creating a
new one. Use `make dev-up` for fast inner-loop work; use the infra repo when you
are testing the GitOps install.

## Troubleshooting

- **Port 8080 or 8443 in use.** Something else on your machine holds the port.
  Stop it, or edit `deploy/kind/cluster.yaml` and recreate the cluster.
- **A step times out.** Re-run `make dev-up`; image pulls on a cold machine can
  be slow. Raise the wait with `TIMEOUT=900s make dev-up`.
- **Start clean.** `make dev-down dev-up`.
