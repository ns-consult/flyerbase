# ADR-0025: Functions and secrets in hosted apps

| | |
|---|---|
| Status | Accepted |
| Date | 2027-01-01 |
| Deciders | Nick (asked for one command and secrets for hosted apps, on the existing cluster), thread on the command (how). Live for our own team's apps only, by Nick's choice; for everybody else it is not decided |
| Issue | none yet |

## Context

An app on the hosted Flyerbase ([ADR-0024](0024-sleeping-environments.md)) is pages, a
database and rules. None of its owner's code runs on our servers, so there is nothing that
could use a secret: in a page, every visitor would see it. Self-hosted environments have
functions, and `flyerbase functions secrets` for what they need.

With functions, strangers' code runs beside other people's data, and uses machines and
traffic that we pay for.

## Decision

1. **Nothing is built or installed here.** What goes online is the files of `functions/` as they are, with
   `app/` and `rules/`, and they are merged, released and undone together. Plain JavaScript or
   TypeScript that needs only Node, `firebase-functions` and `firebase-admin` works from any tool.
   - For npm packages `flyerbase deploy` adds one more file, `functions/npm-packages.json`, with the files of
     the packages that the code imports, as they are in `node_modules` on the owner's computer. So we run no
     install scripts, and need no registry or image for each app. A package with a native part doesn't work.
   - Together they have at most 512 KiB when packed. The SDKs of Stripe and OpenAI with Zod take 300.
2. **One pod runs all functions of an app**, from one image of ours with the kit that already
   [runs Firebase's functions unchanged](../../migrate/firebase-bridge/README.md#run-a-firebase-function-as-it-is).
   The Environment controller makes it in the app's namespace from `spec.app.functions`. It sleeps and wakes with the
   app's services, and the front serves it at `/functions/{name}`. At first these are `onCall` and `onRequest` functions.
   One that writes to the database does it with its caller's token, so the app's rules decide.
3. **Always in gVisor**, on the sandbox nodes that the cluster already has for checks of
   the shared board. Those nodes run none of our services. Without the sandbox a function
   doesn't start. A network policy of its own lets the pod reach web servers on the internet, and the two services of its own
   app that check every caller. It doesn't reach other apps, the cluster's API, the shared Postgres server, NATS,
   the cloud's metadata or a mail server. It has no service account token.
4. **Secrets** are a Kubernetes Secret in the app's namespace, and another in its beta's. Only a
   signed-in person of the team sets or deletes one, in the dashboard or with the command
   after a sign-in in the browser. An app's key, which is in prompts and folders, can list names. Nobody
   reads a value back, the dashboard included. A downloaded app has the names only.
   - The Environment controller writes them, at an endpoint beside the export that checks its
     caller the same way. It takes a value, deletes, and lists names. The caller names the
     Environment, and the Secret's name is fixed.
   - This keeps a value from being shown, and not from the code. A tool's key puts code on the beta, and that
     code can read, print or send away the beta's secrets without anybody's yes. What protects the real
     keys is that the app has its own, and that a person releases the code that gets them. So a new secret goes to the beta
     unless somebody says otherwise. Names in place of values in the logs help against a slip only.
   - Secrets are in no version. Before a release, its page says which ones beta has and the app lacks.
5. **`.env` and `.env.beta`** in `functions/` are the variables of the app and of its beta. They go online
   with the sources, so every tool with a key reads them: `flyerbase deploy` refuses a value that looks like
   a key, and says to make it a secret.
6. **Caps** for each app: one pod with 256 MiB and half a CPU, 60 seconds for a request, and
   the hours that the app may be awake in a month. An operator can pause an app.

## Alternatives considered

- **We make the calls.** An app names a saved key and an approved address, and a service of
  ours adds the key. No code of strangers runs, and for a plain call to one API it is enough.
  But a page could then spend the key as it likes, since nothing of the owner's stands
  between the visitor and the call. It can still come later for the simplest cases.
- **A Knative service for each function**, as self-hosted ones have. Each would start on its own, several seconds in
  gVisor, and take its own memory. They are all the same person's code, so a wall between them protects nobody.
- **One bundled file** made by the command. Merges would leave it behind its sources, and tools without the
  command couldn't change a function.
- **Builds in the cluster**, as for [self-hosted code](0008-functions-from-source.md). Minutes for
  each deploy, a registry that grows, and install scripts that are strangers' code too.
- **Isolates in one process** (workerd). Cheaper for each app, and a start in milliseconds.
  Its makers say that it alone is no sandbox for hostile code, and Firebase's functions expect Node.
- **A cluster only for functions.** The strongest wall, and a second control plane to pay
  for and run. Nick chose the existing cluster.

## Consequences

- The policies in `deploy/hosted/network.yaml` now also stand between owners' code and what all apps share, and need attacks of
  their own first.
- The sandbox nodes go to zero when idle. Somebody who calls the first function then waits for a machine,
  which has to be measured. One Spot machine that always runs avoids it, for roughly 14 to 21 dollars
  a month at the $0.02 to $0.03 an hour that price lists of 2026 show for a `t2d-standard-2`.
- An app's functions send at most 10 Mbit/s (`kubernetes.io/egress-bandwidth`). On GKE that holds from the first byte, and with the
  bandwidth plugin of k3s after a first 270 MB for each new pod. That is at most about 3.2 TB a month for an app that never sleeps, so it slows a bill and doesn't
  end it: before strangers get functions, something has to count. A cluster whose network doesn't know the annotation ignores it.
- No triggers on documents, files or schedules yet. They need the dispatcher in each app, and a way to wake for a schedule.
- A function that never gives the processor back is restarted after a minute, and the app's other functions with it.

## What attacks found

Two apps on a throwaway k3s cluster in one virtual machine, with gVisor (2027-01-01). Each target was also tried from an
ordinary pod, which reached it, except those in the other app's namespace, whose own callers reach them.

| From a function | Result |
|---|---|
| The other app's services and functions, the shared Postgres server and NATS, the front, the cluster's API, the node's kubelet, link-local addresses such as the cloud's metadata server has, a mail server | no connection |
| The sign-in of one app at the other's function | 401 |
| Fill `/tmp` | it wrote 1 GiB in under a second before its limit counted. Now `/tmp` is in memory and ends at 64 MiB |
| Use up memory, or start processes without end | the pod is stopped at its 256 MiB and starts again. Callers got an empty 200 after 65 seconds, and now get a 504 |
| A loop without end, 400 calls that are never answered | half a CPU at most; too many calls get a 429 |
| Print without end | 1.1 GB of logs in 13 seconds, then the pod is stopped |
| Send without end | 15 MB took 0.1 seconds, and with the cap 12.6, once the first 270 MB were used |

During the four before the last the other app's function was called twice a second. It always answered, in under 25 ms.

With the packages of Stripe, OpenAI and Zod a new pod answers after 4 to 5 seconds on a machine that is ready, and so does
an app that slept. It uses 78 MB, gVisor included, and reserves 128 MiB and a twentieth of a CPU.

### On the real cluster

The same from two apps of our own on GKE with Dataplane V2 and GKE Sandbox, on the day it went live there (2027-01-01).

- **Out of reach**, as before: the other app, by name and by address, Postgres, NATS, the front, the dashboard, the boards, the cluster's API
  from inside, kubelets, link-local addresses, mail servers, and name servers outside the cluster. The metadata server itself wasn't tried. An ordinary pod of the
  same namespace did reach Postgres, NATS, the front and the API, so the functions' own policy is what holds.
- **Too much of something** stops the pod of the app that does it: filling its disk, using up memory, starting processes, and 2.5 GB of logs. After a
  loop without end the app answered again in two minutes. The other app, for most of it on the same node, answered every call. No node ran short.
- **The cap on traffic** works: 25 MiB took 22 seconds, three times in a row.
- **Names.** Functions couldn't look any up at first. Dataplane V2 is Cilium, which matches no pod by its address, and the name servers there are
  pods. The policy names them now.
- **A new pod** was ready 6 to 7 seconds after the app was made, on a node that was up. When the cluster takes a node away, its functions
  start again on another one, and a call at that moment took 7 seconds.

## Before everybody gets it

- Something that counts what an app sends, and ends it.
- The functions' logs kept out of the cloud's logging, which bills for them. Owners read them from the
  controller ([Logs of an app's functions](../projects.md#logs-of-an-apps-functions)), not from there.

## Reopen condition

A way out of gVisor that reaches a node, or a bill for functions above what the caps allow.
