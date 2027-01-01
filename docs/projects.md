# Projects on a shared cluster

Several teams can run their projects on one cluster without being able to
reach each other's data. This page is for whoever runs that cluster. For one
team, [the plain install](install-minimal.md) needs none of it.

```sh
flyerbase projects create shop
```

That makes the environment `shop-dev` and installs Flyerbase in it: sign-in,
the Data API with its Postgres, rules and realtime. Each environment is a
project's own copy, such as `dev` or `prod`.

## What separates two environments

| | Each environment has |
|---|---|
| Event log | A NATS account with its own key and storage limit. Accounts can't see each other's streams, and NATS refuses connections without a key |
| Network | Policies that accept connections only from the environment itself and the cluster's own services |
| Database | With [one server for all](#one-database-server-for-all), a database and a password of its own there. Else its own Postgres |
| Sign-in | Its own signing key and token audience, so another project's tokens are refused |
| Share of the cluster | A quota on CPU, memory, volumes and pods |
| User code | Functions and their builds run in gVisor. They reach their own environment, NATS, sign-in, traces and the internet, but no other address in the cluster |

`make shared-cluster` attacks one project from another in each of these ways
on a test cluster, and the same test runs on pull requests that change them.

What environments still share: the nodes (except functions), the gateway and
Knative. Traffic inside the cluster is encrypted only where you turn it on
([Encryption in transit](encryption.md)). If a customer
needs more than that, give them a cluster of their own
([ADR-0020](adr/0020-multi-cluster-placement.md)). The design is
[ADR-0022](adr/0022-shared-cluster-isolation.md).

People who use a project need no access to Kubernetes. Whoever can write to an
environment's namespace, or read its Secrets, controls that environment.

### Deploy from CI

A CI job needs neither. It exchanges its own identity token for one that lives 10 minutes
and allows only [what you name](auth-api.md#a-credential-that-can-only-deploy) in one
environment:

| What you allow | The job may | It also sees | Switched on by |
|---|---|---|---|
| `hosting:www`, `hosting:www/staging`, `hosting:www/pr-*` | Upload, release, roll back and remove a [site](hosting.md#deploying-from-ci) or those channels of it | Those channels' history | `hosting.deployApi` |
| `config:web`, `config:web-*` | Publish and roll back a [flag set](config.md#publishing-from-ci) | The set's flags, targeting rules and history | `config.deployApi` |
| `rollout:function/shop/checkout`, `rollout:function/shop/*` | Start, resume and abort a [rollout](rollouts.md#who-may-start-a-rollout) of a target: a function, ruleset, agent, site or flag set | Those rollouts, and numbers of your Prometheus through their checks | `-issuer` of the rollouts service |

With none of these can it read or write documents, files or accounts, read an event stream or
a Secret, or do anything in another environment. A site and a flag set do reach your
users: whoever may release `www/live` decides what runs in their browsers. Each change names
the credential and the job's run.

Everything else needs the environment's own key or access to the cluster: rulesets, indexes,
functions, schedules, users, erasure and repair. For a whole app,
[`flyerbase deploy`](deploy.md) takes a kubeconfig that may do little else.

## Set up the cluster

You need a cluster whose network enforces NetworkPolicies, the CloudNativePG
operator, and for functions Knative and a `RuntimeClass` named `gvisor`.

Take the files of one [release](https://github.com/ns-consult/flyerbase/releases):
the controllers' manifests name its images, and its `flyerbase` command installs its
chart. From a commit of `main`, [build the
images](install-minimal.md#build-the-images-yourself), and `flyerbase-environments` and
`flyerbase-functions` the same way. Put your registry in the `images:` entry of
`deploy/environments/kustomization.yaml` and `deploy/functions/kustomization.yaml`,
with `newTag: main` in place of the digest, apply these directories with `-k`, and pass
`-set images.repository=$REGISTRY` to `flyerbase projects create`.

Install the controller first: it writes the accounts file, and NATS waits for
it.

```sh
RELEASE=https://github.com/ns-consult/flyerbase/releases/download/v0.1.0
kubectl apply --server-side -f $RELEASE/flyerbase-environments.yaml
helm upgrade --install nats nats --repo https://nats-io.github.io/k8s/helm/charts/ \
  -n nats -f $RELEASE/nats-values.yaml --wait
kubectl -n knative-serving patch configmap/config-features --type merge \
  -p '{"data":{"kubernetes.podspec-runtimeclassname":"enabled"}}'
```

The last line lets Knative run functions in gVisor. Without it Knative refuses
them, so a function never runs outside the sandbox by mistake.

Check the flags in
[`controller.yaml`](../deploy/environments/controller.yaml) against your
cluster:

- `-nats-servers`, `-nats-replicas` and `-nats-capacity` match
  `nats-values.yaml`. The controller refuses an environment whose event log
  would not fit.
- `-network-not-internet` holds the address ranges of your pods, Services,
  nodes and Kubernetes API. The default is every private range. Add yours if
  one of them is public, or functions can reach it.
- `-network-metadata-server` lets functions that ask for a
  [cloud identity](functions.md#a-cloud-identity) reach the cloud's metadata server. It is
  empty by default. Set it only where every node pool has Workload Identity.
- `-network-from` lists the namespaces that may connect to every environment:
  the gateway, Knative, the Postgres operator and monitoring.
- `-function-runtime` is the `RuntimeClass`.

**An existing NATS does not switch in place.** After a restart, streams made
without accounts disappear from view. Start with accounts, or back the streams
up and restore them into the new accounts.

### One database server for all

By default each environment runs its own Postgres. For many small ones, one server with a
database for each takes far less memory, and an environment starts in seconds. Add the
component to a kustomization of your own, in a checkout of the release, and apply that in
place of `flyerbase-environments.yaml`. The operator CloudNativePG must be there first.

```yaml
resources:
  - deploy/environments
components:
  - deploy/environments/postgres
```

- **Apart.** Each environment signs in as a role that can connect to its own database only,
  and takes at most 12 connections. Functions can't reach the server at all. What the
  environments do share is the server's processor, memory and disk: watch those, and give a
  heavy one a cluster of its own.
- **Losing it** loses no documents. The databases are copies of the event logs, and each
  environment builds its own again when it restarts. Until then its reads fail.
- **Switching** works for an environment that is there already: run `flyerbase projects
  create` for it again. Its own Postgres is deleted, and its documents are read back from
  its event log. What it kept in Postgres besides documents, such as an Iceberg catalog, isn't.
- **A server of your own** needs no component: give the controller `-shared-postgres` with
  the URI of a superuser, and the password in `PGPASSWORD`.

### Addresses, and apps that sleep

With the component `deploy/environments/front`, every environment has an address without
a certificate or a route of its own, and stops while nobody uses it. Use it together with the one
database server above: an environment's own Postgres doesn't stop.

```yaml
resources:
  - deploy/environments
components:
  - deploy/environments/postgres
  - deploy/environments/front
patches:
  - patch: |
      apiVersion: v1
      kind: ConfigMap
      metadata: {name: flyerbase-front, namespace: flyerbase-system}
      data: {domain: apps.example.com}
```

Point the DNS name `*.apps.example.com` at your gateway, give it a wildcard certificate, and
route that host to the Service `flyerbase-front`, port 8080, in `flyerbase-system`. The
gateway must set `X-Forwarded-For`. Use a domain that serves nothing but these apps, since
a page of one can set cookies for the others.

| Address | Goes to |
|---|---|
| `shop.apps.example.com` | The environment `prod` of the project `shop` |
| `shop--dev.apps.example.com` | The environment `dev` |
| `/auth/` there | Sign-in: `/auth/v1/accounts:signInAnonymously` |
| `/v1/`, `/ofrep/` | The other APIs, as at [the edge](edge.md) |
| Every other path | [Hosting](hosting.md), if the environment has it |

After 15 minutes without a request or an open connection, an environment goes to sleep: its
services stop. Its data stays. The next request starts them again and waits for that, 5 to 8
seconds. Someone who opens a page sees "Waking up" for as long. While an environment sleeps,
its schedules and triggers wait too, so give one that needs them `sleepAfter: 0s`.

These limits are in `spec.limits` of an Environment, or of a Project for all of its
environments:

| Limit | | Default |
|---|---|---|
| `sleepAfter` | How long without use before it sleeps. `0s` never does. At least a few minutes | `-default-sleep-after`: `15m` with this component |
| `awakeHours` | Hours that it may be awake in a calendar month, in UTC. After that it sleeps until the next | `-default-awake-hours`: no limit |

`kubectl get environments` shows which are awake, and `status.usage` for how long in this
month. To stop one, for example for abuse:

```sh
kubectl patch environment shop-dev --type merge -p '{"spec":{"paused":true}}'
```

`-max-awake` of the controller limits how many are awake at once. The front has limits for each
environment too: `-rate` and `-burst` for requests per second, `-open` for open connections,
`-body` for the size of a request, and `-bytes-per-day`. Each replica counts for itself.

### Apps without Helm

With the component `deploy/environments/apps`, whoever may write an Environment can make a whole
app: a web page of yours, for example, that has no other rights in the cluster. The
controller installs the chart by itself. It needs the two components above.

```yaml
components:
  - deploy/environments/postgres
  - deploy/environments/front
  - deploy/environments/apps
configMapGenerator:
  - name: flyerbase-app-values
    namespace: flyerbase-system
    files: [values.yaml]
```

`values.yaml` is your copy of
[`deploy/environments/apps/values.yaml`](../deploy/environments/apps/values.yaml), with your
domain. It is what all apps have in common, over the chart's minimal profile. `{project}`, `{env}`
and `{label}`, the name in the address, stand for the app's own. A changed file reaches
every app. An app is Deployments, Services, ConfigMaps and nothing else: the controller
refuses to start with values that need more.

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Environment
metadata:
  name: shop-prod
spec:
  project: shop
  environment: prod
  app:
    types: {items: Item}
    rules:
      schema.cedarschema: |
        ...
      items.cedar: |
        ...
```

The app answers at its address about 15 seconds later, and a change of its rules
counts within a few. Rules that don't load are refused, and those before stay: the condition
`Installed` says why. Deploy its page [through the deploy API](hosting.md#deploying-from-ci) at the
same address.

Queries that the rules limit may need [indexes](data-api.md#queries): `spec.app.indexes` has them as the text of a
`firestore.indexes.json`.

#### Functions of an app

The controller can run an app's `onCall` and `onRequest` functions, with no right for its owner in the cluster. Build
the image of the [bridge kit](../migrate/firebase-bridge/Dockerfile) and give it to the controller with
`-app-functions-image`, or its digest in the `-app-values` beside those of the services, as
`images.digests.flyerbase-app-functions`. Without either, an app with functions is refused.

`spec.app.functions.files` is the folder of the functions: a JSON object of the files' texts by name, packed with gzip.

```sh
jq -n --rawfile a functions/index.js '{"index.js": $a}' | gzip | base64 -w0
```

- They are at `/functions/{name}` of the app's address. One in a group, `admin.cleanUp`, is at `/functions/admin-cleanUp`.
- Their code finds `firebase-functions` and `firebase-admin`. Other npm packages are in `npm-packages.json`, which
  [`flyerbase deploy`](deploy.md#to-the-hosted-flyerbase) writes.
- `.env` and `.env.{environment}` among the files are their variables, and the [secrets](#secrets-of-an-app) of the app are
  in their environment too. A function that names a secret that isn't set answers 500, and its log says which.
- All of them run in one pod with 256 MiB and half a CPU, in the RuntimeClass of `-function-runtime` (gVisor unless you
  change it). It sleeps and wakes with the app. A function has 60 seconds.
- The pod reaches web servers on the internet, and the sign-in and Data API of its own app. That is a
  NetworkPolicy, so the cluster's network has to enforce those.

#### Files of an app

An app can keep files, such as photos that people add. With `storage.store: nats` in `values.yaml`, as in ours, an app has
the [Storage API](storage.md) as soon as its schema declares `entity StorageObject`, and no bucket is needed:

```cedar
entity Folder in [Folder];
entity StorageObject in [Folder] = {path: String, owner?: User, size: Long, contentType: String};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Workload], resource: [StorageObject], context: RequestContext};
```

Your policies say who may do what, as for [any file](storage.md#rules). The files are [in the app's NATS
account](storage.md#without-a-bucket), 100 MiB in all and 10 MiB each unless `storage.nats` says otherwise. Take the
declaration away, and the service goes, but the files stay.

### A board for each project

`flyerbase-boards` gives each project the board of [shared problems](problems.md), for the people and coding
tools that build it, and keeps the project's code in a Git repository that none of them has to know about. It
is one process for all projects, for a service of yours that signs people in and makes their apps.

- **The board's data** is in an environment of its own beside the app, `board` by default. `GET /app.json` has
  what goes in its `spec.app`. It sleeps like the app does, and costs nothing meanwhile.
- **Whoever calls** brings two tokens of that environment's Auth API: in `X-Board-Token` one of your service,
  a workload with the roles `desk`, `checker` and `boards`, and in `Authorization` one of the person or of
  [their agent](auth-api.md#tokens-that-a-server-mints). The process has no rights of its own. It checks both
  against that environment's keys, so what one project's tokens open is that project.
- **Finished work waits on beta**, once you have asked for that with `POST /beta`. Put that branch online at an
  address of its own, and the main one at the app's. A release takes all that is on beta, exactly as people
  tried it, and any earlier release can come back. The board says of each item where it is.
- **Items have no locked tests.** Agents take them in their own words, and people see the result.
- **Each change is looked at before it goes online,** without running it: code that no browser reads, files and
  imports that lead nowhere, and keys in files. `POST /merge` answers with the mistakes that the change brings, also those
  that it only makes together with somebody else's, and your service decides whether it goes on. What was wrong
  before doesn't count against it.
- **Another agent reviews what one finished,** with `desk_read_next` and `desk_read`. Any other agent may, whatever
  model it runs. What it finds stands beside the change on the Release page, with what the change does to the rules
  and which other sites it loads code from. It stops nothing: a person sends the item back or releases it.

| Under `/boards/{project}` | |
|---|---|
| `PUT` | Opens the board, or brings it up to date: `{"title", "owner", "people"}`, by their ids in that environment. |
| `/mcp` | The desk's tools, for the pages and for agents. |
| `/problems/`, `/mine/`, `/progress/` … | The pages. Answer `/shared/config.json` yourself, with the path of your sign-in as `siteAuth` and, to put the pages in your own frame, a `project`: `{"name", "home", "app", "agents", "hide", "tabs"}`. With `releases`, a path of yours that answers with `GET /releases` and carries out a `POST` of `{"on", "commit"}`, the Release page has a button for it. |
| `POST /merge` | Merges a tool's files into the newest ones: `{"base", "files", "message", "author", "task"}`. The answer has the merged files, or those that clash, with Git's marks in them. `faults` has the mistakes that it brings: `{"check", "path", "line", "text"}`. |
| `POST /land` | Makes a merge the newest once you have it online, and its item done: `{"on", "commit", "task", "note"}`. |
| `POST /beta` | Has changes collect on the branch `beta` from now on. What is there by then counts as released. |
| `GET /releases` | Where the two branches stand: `{"beta", "main", "same", "waiting", "releases"}`. |
| `POST /release` | Records that a version is online for everybody now, with a person's token: `{"on", "commit"}`, the release before it, and beta's newest commit or an earlier release. |
| `GET /files`, `GET /bundle` | The newest files, or with `?commit=` those of a release, and everything as a file that `git clone` takes. |
| `DELETE` | Removes the code. The board goes with its environment. |

`deploy/environments/boards` is a component with its Deployment, a disk and a NetworkPolicy that lets only
your service's namespace in. Nobody else should reach it. Set the domain with the front's.

### Secrets of an app

A service of yours can keep the secrets of an app's functions without a right to any Kubernetes Secret. Add the
component `deploy/environments/secrets` beside `deploy/environments/export`, and bind the ClusterRole
`flyerbase-secrets` to the service's account. Its token is for the audience `flyerbase-export`.

| At `flyerbase-export.flyerbase-system:8080` | |
|---|---|
| `GET /v1/environments/shop-prod/secrets` | The names, and when each was set: `{"secrets": [{"name", "set"}]}` |
| `PUT /v1/environments/shop-prod/secrets/STRIPE_KEY` | Saves the body as the value, and starts the functions again that read it |
| `DELETE /v1/environments/shop-prod/secrets/STRIPE_KEY` | Deletes it |

Nothing reads a value back. An app has at most 50, of 64 KiB each and 512 KiB together. They are in
the Secret `app-secrets` of its namespace. The file of an export has only their names.

### Logs of an app's functions

With the component `deploy/environments/logs` beside those two, and the ClusterRole `flyerbase-logs` for your service,
`GET /v1/environments/shop-prod/logs` gives the last 300 lines that the app's functions wrote, oldest first:
`{"deployed", "running", "functions", "notes", "lines": [{"time", "severity", "text"}]}`. `functions` are the names that they
answer to, and `notes` say what doesn't run and why. Both are from their start, so `functions` is `null` until then. It also says when they stopped by themselves, for example because
they took too much memory. The lines go with the pod, so an app that sleeps has none. Where a secret's value is
in a line, its name is shown instead. That helps against a slip, not against code that wants to give the value away.

## Take an app elsewhere

An app [without Helm](#apps-without-helm) can leave the cluster in one file, and run on from it
in any other cluster that is [set up](#set-up-the-cluster) with the same three components: from a
service that hosts it to a cluster of your own, or the other way. You need our command on your
computer: `go install github.com/ns-consult/flyerbase/cmd/flyerbase@latest`.

```sh
flyerbase projects export shop -env prod -o shop.tar
flyerbase projects import shop.tar          # with the kubeconfig of the other cluster
```

The file has the rules, the types, the page, all documents with their history, the accounts and
the key that signs people in. **Keep it like a password.** A project's [board](#a-board-for-each-project) is in
it too, in the same way. It doesn't have:

- Uploaded files that are in a bucket, and what an archive already moved out of the event log.
- Passwords, which are in Keycloak. People who sign in by an email link or with Google need none.
- The project's other environments, such as a beta with its own data.
- Settings in the operator's `values.yaml`, such as who sends the mails and
  who may sign up. Those are the other cluster's.

The app keeps running while it is exported. What people write after that isn't in the file, so
pause them, or announce the move, before the last export. The import refuses a file that was cut short, and an
app that runs there already. After a failure, run it again. At a new address people sign in once
more, and find their account.

A program that offers this to an app's owner, such as a dashboard, needs the component
`deploy/environments/export`. The controller then serves the same file:

```sh
curl -fH "Authorization: Bearer $TOKEN" -o shop.tar \
  http://flyerbase-export.flyerbase-system:8080/v1/environments/shop-prod/export
```

`$TOKEN` is the program's service account token for the audience `flyerbase-export`, and the
account needs the ClusterRole `flyerbase-export`. That is the right to read everything in every
app, so check in the program who may have which file.

With `?with=shop-board` the board comes along. The project's code is a file of `flyerbase-boards`
(`GET /boards/shop/bundle`), which the program puts in front: write a tar entry `code.bundle`, no end of the
archive, and then the export as it comes. `flyerbase projects import` makes a folder of it, a Git repository with every
change and the branches `main` and `beta`. Without a cluster, the code comes out like this:

```sh
tar xf shop.tar code.bundle
git clone code.bundle shop
```

### Carry on with its agents

An app that came with its board goes on where it was: the roadmap, who did what, the reviews and the
releases. In the directory with the folder that the import made:

```sh
flyerbase projects open shop                 # prints an address for your browser
flyerbase projects join shop claude-code     # a folder for an agent: shop-claude-code
```

`open` serves the console's Swarm pages on your computer, until you close it with Ctrl-C. It uses your kubeconfig, so whoever
runs it can do there what they can do in the cluster, and the address it prints is for you alone. The first time it
also makes `shop-beta`, which has the newest version and no data.

`join` makes a folder with the newest files for one agent, and sets up the roadmap as an MCP server for Claude Code, Cursor and
Antigravity. Its `GUIDE.md` tells the agent how to work: it takes an item, builds it and finishes it with
`flyerbase deploy -done ITEM -note TEXT`. That puts the folder together with what other agents changed, and the result on
beta. You release it on the Release page, and can put an earlier release back there. `open` has to run meanwhile, at the
same port: the agents' folders name it.

The Data and People pages beside Swarm show [what is in the app](#see-and-change-an-apps-data) and in its beta, and who has signed in. Functions shows [what runs on the server](#see-an-apps-functions).

The code is in `shop/.git/flyerbase/`, and a remote named `flyerbase` leads to it. `git pull flyerbase main` in `shop` gets what is
released, and `git fetch flyerbase` what is on beta. This is for one person at a time, on one computer: two people who open the same app
each have code of their own.

### See and change an app's data

The console's Data page lists an app's collections and their entries. You can read an entry, change its
fields and delete it. The data service has no way round an app's rules, for nobody, so this is a rule
too. An environment with `spec.app.console: true` gets it beside its own rules, and `flyerbase projects open` sets that:

```cedar
@id("flyerbase-console")
permit (principal is Workload, action, resource)
when { principal.roles.contains("admin") };
```

- It is for a token that is signed with the environment's key, for a workload with the role `admin`. People and agents
  get nothing from it, whatever their roles are.
- A `forbid` of the app's rules counts for the console too: what it keeps from everybody, the page doesn't show.
- Rules whose schema has no `Workload` with `roles` stay as they are, and the page shows what they allow.
- A change goes the same way as the app's own: it is in the entry's history, and functions see it. If somebody else changed
  the entry meanwhile, the page doesn't overwrite it.

The Files page lists the [files](#files-of-an-app) in the app's buckets, by folder. You can open, download and delete a file,
and add one. The same rule lets it, and it asks before it replaces a file.

The People page lists the accounts of everybody who has signed in, with the [calls that manage
users](auth-api.md#managing-users-from-a-server). You can block somebody, sign them out on every device, and delete their account.
What they put into the app stays.

The pages ask when you open or press something, and never by themselves, so an open tab doesn't keep
an app awake. `files` in the `project` of `/shared/config.json` has the same places as `data`, and the address of each environment as `app`. A program that serves the console's pages puts the environment's token in the header
`X-App-Token` of `/boards/{project}/appdata/{environment}/...` at `flyerbase-boards`, and decides who may.

### See an app's functions

The console's Functions page shows the [functions](#functions-of-an-app) of the app and of its beta: which ones run, which
can't and why, and the last 300 lines that they wrote. You can set and delete their secrets there. The
page never shows a secret's value, and neither does any answer that it gets.

Functions sleep with the app, and then there is nothing to read. The page asks when you open it or press Refresh.

A program that serves the console's pages puts `functions` in the `project` of `/shared/config.json`, a list of
`{"name", "at", "app"}` with the address of each environment as `app`. At `at` it answers these, and decides who may:

| Under `at` | |
|---|---|
| `GET state` | What [the logs](#logs-of-an-apps-functions) have, and `secrets`, a list of `{"name", "set"}` |
| `PUT secrets/{name}` | Sets one: `{"value"}` |
| `DELETE secrets/{name}` | Deletes it |

## Create

```sh
flyerbase projects create shop -name "Shop" -memory 16Gi -rules ./rules -f values.yaml
flyerbase projects create shop -env prod
flyerbase projects list
```

The command waits until NATS accepts the environment's key, which takes up to
about a minute. Then it installs the [minimal profile](install-minimal.md) with
your chart values on top. Without `-rules` it starts with the quickstart's:
people write notes, and may share them.

Run it again to change values or rules, or to finish an install that failed.
It keeps the values, signing key and rules that you don't give again.

Limits that you don't set come from the project, then from the controller's
`-default-*` flags: 2 CPUs, 8 GiB of memory, 10 GiB of volumes, 30 pods and a
1 GiB event log.

## With GitOps

The command creates two resources, which you can keep in Git instead:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: Project
metadata:
  name: shop
spec:
  limits:
    memory: 16Gi
---
apiVersion: flyerbase.dev/v1alpha1
kind: Environment
metadata:
  name: shop-prod # {project}-{environment}
spec:
  project: shop
  environment: prod
```

Once the `Environment` is `Ready`, install the `flyerbase-env` chart in the
namespace `fb-shop-prod` with `nats.nkeySecret: flyerbase-nats`, and with
`nats.replicas` as in the environment's status.

## Change an environment's NATS key

The Secret `flyerbase-nats` in the environment's namespace is what its services sign in to
NATS with. For a new one, delete the Secret and have the controller look at its environments
again:

```sh
new_key() {
  kubectl -n fb-shop-prod delete secret flyerbase-nats
  kubectl -n flyerbase-system rollout restart deploy/flyerbase-environments
  until KEY=$(kubectl -n fb-shop-prod get secret flyerbase-nats -o jsonpath='{.data.publicKey}' 2>/dev/null) && [ -n "$KEY" ]; do sleep 1; done
  # Until it is in the servers' configuration.
  until kubectl -n nats get configmap flyerbase-nats-accounts -o yaml | grep "$(base64 -d <<<"$KEY")" >/dev/null; do sleep 1; done
}
new_key
```

Then restart the services, which read the key when they start:

```sh
kubectl -n fb-shop-prod rollout restart deploy
```

NATS takes the old key beside the new one for an hour, so nothing is cut off meanwhile.
Restart what else uses the key within that hour too, such as a job in CI or a Function that
has it in its env.

**If the key has leaked**, an hour is too long. Run `new_key` twice, then restart
the services. NATS keeps only the newest old key, so the leaked one is refused as soon as the second
change is there, and whoever is connected with it is cut off. Your own services are too,
until they have restarted.

## Delete

```sh
flyerbase projects delete shop -env dev -confirm shop-dev
flyerbase projects delete shop -confirm shop
```

This deletes the namespace, the Postgres data and the event log, with no undo.
Deleting the `Environment` or `Project` resource does the same, without asking.

## When an environment is not ready

`flyerbase projects list` shows the reason, and `kubectl describe environment`
the details.

| Reason | What to do |
|---|---|
| `NoProject` | Create the `Project` it names |
| `NamespaceExists` | The namespace was there before. The controller won't take it over: choose another name or delete it |
| `NoCapacity` | NATS has no room for the event log. Lower `eventLog`, or grow the NATS volumes and `-nats-capacity` |
| `WaitingForNATS` | Normal for about a minute. After that, check that NATS runs with `nats-values.yaml` |
