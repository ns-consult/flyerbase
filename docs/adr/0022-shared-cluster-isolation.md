# ADR-0022: Projects share a cluster behind a NATS account, a namespace and a network policy each

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-24 |
| Deciders | Nick Stoddart (make clusters safe to share); the mechanism is the author's proposal |
| Issue | [#622](https://github.com/ns-consult/flyerbase/issues/622) |

## Context

The [spec](../architecture/spec.md) (sections 6 and 13) promises that each
project environment is isolated: a namespace, network policies, quotas, a
NATS account and its own sign-in realm. Today an env has its own namespace,
services, Postgres and token audience. The rest is missing, and the largest
gap is NATS. It holds the commit log of every env, all in one account, and it
accepts any connection without credentials. A function in one project could
read or forge another project's events.

That is fine while one team owns every env on the cluster. It is not once
teams that do not trust each other share one.

The constraints:

- The commit log is the source of truth, so NATS is the boundary that matters
  most. Subject permissions alone would not do: the JetStream API is a set of
  shared subjects.
- Installs that serve one team must keep working with no change.
- Kubernetes is the control plane (spec principle 4), so a tenant is a
  resource, not a row in another database.

## Decision

**An env is the unit of isolation. A controller makes its boundary; the Helm
chart fills it.**

### 1. One NATS account per env, signed in to with an nkey

Each env gets the account `fb-{project}-{env}`, with a storage limit. The
env's services sign in with a user nkey. The server's configuration holds only
the public key; the seed is a Secret in the env's namespace.

Accounts live in the server's configuration, in an included file that the
controller writes and NATS reloads without dropping connections. Streams in
different accounts never see each other, so stream names, subjects and code
stay as they are.

A shared cluster's NATS accepts no anonymous connections, and does not start
until the accounts file exists.

### 2. `Project` and `Environment` resources

Both are cluster-scoped, in `flyerbase.dev/v1alpha1`. For each `Environment`
the controller makes:

- the namespace `fb-{project}-{env}`, labelled as the Function controller
  expects
- the nkey Secret and the NATS account
- network policies: no traffic from other envs, and functions reach
  their own env, the internet, and in the cluster only NATS, sign-in and
  traces
- a `ResourceQuota` and a `LimitRange`

Its `Ready` condition is true once NATS accepts the env's key. The chart
release is installed into that namespace as before, by Helm or Argo CD. The
boundary is outside the chart so that no chart value can turn it off.

### 3. Functions are sandboxed on shared clusters

Function pods run user code, so an env can require a `RuntimeClass` for them.
Shared clusters set gVisor, as agent-written code already does
([ADR-0012](0012-agent-sandbox.md)).

### 4. One Postgres server, if the cluster has one for all (added 2026-12-30)

Each env had its own Postgres. That was most of a small env's memory, and most of the time
that it takes to start. The controller can instead give each env a database and a role on
one server. An env's role can connect to no other database, and only Flyerbase's own
services have it: functions can't reach the server. The database is a projection of the
env's own log ([ADR-0009](0009-projection-store-postgres-jsonb.md)), so this shares
processor, memory and disk, and never the source of truth.

Measured on one node with a nearly empty env: 37 MiB for the env's pods instead of 107 MiB
with its Postgres, and 5 to 8 s from no pods to ready instead of 27 s.

## Alternatives considered

- **NATS operator mode (accounts as signed JWTs).** New accounts work at once,
  and limits travel in the token. It adds an operator key and an account
  resolver to run and protect, for a cluster that holds at most about a hundred
  envs. The configuration file needs neither, holds no secrets, and can be read
  in one place. The services' side is the same nkey either way.
- **Subject permissions inside one account.** Every env would share one
  JetStream API and one storage limit. One wrong pattern exposes everything.
- **A NATS cluster per env.** The strongest boundary, but three more pods and
  volumes per env, which costs more than the rest of a small env.
- **A virtual cluster per project.** Isolates the Kubernetes API, which
  projects don't use directly, and shares nodes and network all the same.
- **The chart renders its own network policy and quota.** Then whoever writes
  the values can remove them.

## Consequences

- **Easier.** Teams can share a cluster, and creating a project is one
  resource instead of a pull request.
- **Harder.** The controller can create namespaces and Secrets across the
  cluster, so it is as sensitive as the cluster's admin and runs no user input
  as code. A new env waits for the kubelet to deliver the accounts file to each
  NATS pod, up to about a minute.
- **A short gap at each change.** NATS reloads when an env is added or
  removed. Connections stay up and publishes go through, but for a few
  milliseconds JetStream API calls in every account, such as creating a
  consumer, can fail with "no responders". The commit log already retries.
- **Existing installs do not switch in place.** NATS can add accounts beside
  the anonymous one while it runs, but after a restart JetStream no longer
  serves the anonymous account and its streams disappear from view. So an
  install either has no accounts, as today, or starts with them. Moving one
  over means backing up its streams and restoring them into the accounts.
- **Not covered.** Traffic to NATS is encrypted only with `nats.tls`
  ([docs](../encryption.md)), added after this decision. Envs still share nodes, except for sandboxed functions, and share the gateway.

## Reopen condition

Move to operator mode if a cluster needs more than about 100 envs, or if the
wait for a new account becomes a complaint. Revisit sharing nodes at all if a
customer needs a compliance boundary: that is a cluster of its own
([ADR-0020](0020-multi-cluster-placement.md)).
