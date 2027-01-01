# ADR-0025: Functions and secrets in hosted apps

| | |
|---|---|
| Status | Proposed |
| Date | 2027-01-01 |
| Deciders | Nick (asked for one command and secrets for hosted apps, on the existing cluster), thread on the command (how). Running owners' code on the live cluster is not decided |
| Issue | none yet |

## Context

An app on the hosted Flyerbase ([ADR-0024](0024-sleeping-environments.md)) is pages, a
database and rules. None of its owner's code runs on our servers, so there is nothing that
could use a secret: in a page, every visitor would see it. Self-hosted environments have
functions, and `flyerbase functions secrets` for what they need.

With functions, strangers' code runs beside other people's data, and uses machines and
traffic that we pay for.

## Decision

1. **The command bundles, and nothing is built here.** `flyerbase deploy` makes one
   JavaScript file of `functions/` on the owner's computer, with the packages that it uses.
   We run no install scripts and need no registry for each app. A package with a native part
   doesn't work.
   - The sources go online too, since other tools and a download need them. The server merges
     those, and never a bundle.
   - A bundle says which sources it was made from, by their hash. If a merge brought in others'
     changes, the server refuses the functions, and the command pulls, bundles again and resends.
   - Sources and bundle are in the same commit as pages and rules, so a release or an undo moves
     all of them together.
2. **One image of ours runs it**, with the kit that already
   [runs Firebase's functions unchanged](../../migrate/firebase-bridge/README.md#run-a-firebase-function-as-it-is).
   Each export is a `Function` in the app's own namespace, which the Environment controller
   makes from `spec.app`. The dashboard still has no rights in that namespace.
3. **Always in gVisor**, on the sandbox nodes that the cluster already has for checks of
   the shared board. Those nodes run none of our services. Without the sandbox a function
   doesn't start. The network policies of
   [ADR-0022](0022-shared-cluster-isolation.md) let it reach its own environment and the internet,
   and not other apps, the cluster's API, the shared Postgres server or the cloud's metadata.
4. **Secrets** are a Kubernetes Secret in the app's namespace, and another in its beta's. Only a
   signed-in person of the team sets or deletes one, in the dashboard or with the command
   after a sign-in in the browser. An app's key, which is in prompts and folders, can list names. Nobody
   reads a value back, the dashboard included. A downloaded app has the names only.
   - The Environment controller writes them, at an endpoint beside the export that checks its
     caller the same way. It takes a value, deletes, and lists names. The caller names the
     Environment, and the Secret's name is fixed.
   - Secrets are in no version. Before a release, its page says which ones beta has and the app lacks.
5. **`.env` and `.env.beta`** in `functions/` are the variables of the app and of its beta.
6. **Caps** for each app, all in our configuration: 10 functions, 256 MiB and half a CPU for
   each instance, 2 instances, 60 seconds for a request, and the hours that it may be awake in
   a month. Mail ports are closed. An operator can pause an app.

## Alternatives considered

- **We make the calls.** An app names a saved key and an approved address, and a service of
  ours adds the key. No code of strangers runs, and for a plain call to one API it is enough.
  But a page could then spend the key as it likes, since nothing of the owner's stands
  between the visitor and the call. It can still come later for the simplest cases.
- **Builds in the cluster**, as for [self-hosted code](0008-functions-from-source.md). Minutes for
  each deploy, a registry that grows, and install scripts that are strangers' code too.
- **Isolates in one process** (workerd). Cheaper for each app, and a start in milliseconds.
  Its makers say that it alone is no sandbox for hostile code, and Firebase's functions expect Node.
- **A cluster only for functions.** The strongest wall, and a second control plane to pay
  for and run. Nick chose the existing cluster.

## Consequences

- The comment in `deploy/hosted/network.yaml` that no pod runs its owner's code stops being
  true: the policies there become the first wall, and need attacks of their own first.
- The sandbox nodes go to zero when idle. Somebody who calls the first function then waits for a machine,
  which has to be measured. One Spot machine that always runs avoids it, for roughly 14 to 21 dollars
  a month at the $0.02 to $0.03 an hour that price lists of 2026 show for a `t2d-standard-2`.
- Traffic out of the cluster has no cap in Kubernetes. Before strangers get functions, it has to
  go through something that counts it, or one app can make a bill.
- An app that sleeps runs no schedules, so those stay off until an app can wake for them.

## Before it goes live

On a throwaway cluster, with two apps of different teams: reach the other app, its secrets, the
shared services, the cloud's metadata and the cluster's API from a function; fill memory, disk and
processes; call without end. Then measure the start of a function, with a machine ready and without,
and what an app with functions reserves. Nick decides with those results.

## Reopen condition

A way out of gVisor that reaches a node, or a bill for functions above what the caps allow.
