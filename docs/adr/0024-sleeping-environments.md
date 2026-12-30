# ADR-0024: Idle environments sleep behind one front

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-30 |
| Deciders | Nick (asked for hosted apps where idle ones sleep and free use has a cap), hosted Flyerbase thread (how) |
| Issue | #1421 |

## Context

Whoever hosts many small apps on one cluster ([ADR-0022](0022-shared-cluster-isolation.md))
pays for the memory of all of them, and nearly all are idle nearly always. An environment's
services keep no state: the event log is in NATS, and the documents on the shared Postgres
server can be built again from it. So they can stop, if something starts them again when a
request comes.

Each environment also needs an address. With the chart's own edge that is a listener and a
certificate each, and a Gateway takes 64 listeners.

## Decision

1. **A front for all environments.** `flyerbase-front` serves `*.{domain}` behind the
   gateway, with one certificate. The host names the environment, and the path the service, as
   in the chart's routes. An app's page and its APIs share an origin.
2. **The Environment says whether it runs.** The front moves the annotation
   `flyerbase.dev/last-active` forward while an environment is used. The Environment
   controller scales its Deployments to 0 after `limits.sleepAfter`, back up after a new
   request, and says so in the condition `Awake`. The front needs no rights in any
   environment's namespace.
3. **The front holds requests while an environment wakes**, by dialing its service until
   a pod takes the connection. A person who opens a page sees one that loads itself again.
4. **Caps.** `limits.awakeHours` for each month, counted in the status. `spec.paused` as
   the switch for abuse. `-max-awake` for the cluster. In the front, for each environment:
   requests per second, open connections, size of a request and bytes sent.

Measured on one node: 5 to 8 s from the first request to its answer. Asleep, an environment
costs its event log's storage, and its NATS account.

## Alternatives considered

- **Knative for the services**, as for functions. It scales to 0 and holds requests, but adds
  a proxy container to each pod, more than the 12 MiB that our services take, and knows
  nothing of an environment's month. The data service also works without requests: it reads the
  log.
- **KEDA with its HTTP add-on.** One more operator, with an object for each service. The
  caps and the addresses would still be ours to build.
- **The chart's own edge for each environment.** Right for a few environments with hosts of
  their own. Not for thousands.

## Consequences

- Nothing runs in an environment that sleeps. Schedules and triggers wait until the next request.
- An open connection keeps an environment awake, also one of a forgotten browser tab.
  `awakeHours` ends that.
- An environment with a Postgres server of its own keeps that running.
- The front's limits count in each replica, and start again when it restarts.
- The front is in the path of every app. It keeps no state, and runs twice.
- Apps on `*.{domain}` can set cookies for each other, unless the domain is on the
  [Public Suffix List](https://publicsuffix.org/). Use a domain that serves nothing else.
