# Changelog

What changes for those who run Flyerbase or build on it. Each release has a section
here, and its [GitHub release](https://github.com/ns-consult/flyerbase/releases) shows
the same text. A section has:

- **Breaking**: what worked before and doesn't, or works differently, with what to do.
- **Steps by hand**: what an operator must do that `helm upgrade` doesn't.
- **New** and **Fixed**: what is worth knowing, not every change.

[docs/compatibility.md](docs/compatibility.md) says what may change between releases.

## 0.1.0

The first numbered release. Flyerbase is pre-alpha.

### Breaking

Nothing: there is no release before it. If you ran a commit of `main`, the images and
the chart now come from `ghcr.io/ns-consult`, and `image.repository` in the chart's
values names them. `principal.emailVerified` is now what the identity provider said. It
was true for everybody who isn't anonymous. Who signed in before the Auth API kept that
gets it at their next sign-in.

### Steps by hand

None for a new install. Follow [docs/projects.md](docs/projects.md), or
[docs/install-minimal.md](docs/install-minimal.md) for a small one.

### New

- An image of each service for amd64 and arm64, signed and with its list of parts, the
  chart, the controllers' manifests, and `flyerbase` and `flyerbase-emulator` for Linux
  and macOS ([docs/releasing.md](docs/releasing.md)).
- The document database with its Data API, realtime listeners, rules, sign-in, storage,
  hosting, messaging, config, functions and rollouts.
- An endpoint that Firebase's own Firestore SDKs talk to unchanged
  ([docs/firestore-api.md](docs/firestore-api.md)), and a way to move from Firebase in
  steps ([docs/migrating-from-firebase.md](docs/migrating-from-firebase.md)).

- `flyerbase users export` writes every user to a file, and `flyerbase users import` brings
  them back ([docs/auth-api.md](docs/auth-api.md#exporting-users-and-restoring-them)).
- What a command changes with an environment's own keys says who ran it, and
  `flyerbase changes` lists those changes. [Security controls](docs/security-controls.md)
  says what an audit asks for, and which part is yours.
- CI can deploy sites with no secret stored there and no access to NATS or the bucket:
  `flyerbase hosting deploy -url` signs in with the job's own identity token and goes through
  a deploy API, `hosting.deployApi` in the chart
  ([docs/hosting.md](docs/hosting.md#deploying-from-ci)).
- `flyerbase bench transactions` measures what transactions on one document cost
  ([docs/scaling.md](docs/scaling.md#transactions-on-one-document)).
- `flyerbase deploy` takes an app's rules, indexes, functions and sites to an environment with
  one command, from CI too, waits until each is live, and reports what changed. It warns of
  a site's rewrite to a function that isn't there ([docs/deploy.md](docs/deploy.md)).
- What functions, their builds and Flyerbase's services write can be kept after their pods are
  gone: apply `deploy/observability/logs`, read it with `flyerbase functions logs`, also with
  a sign-in and no access to the cluster, and alert on it ([docs/observability.md](docs/observability.md#function-logs)).
- An admin's own agent can find out where work is stuck, with two read-only MCP tools of the
  data service: `data.diagnose` in the chart
  ([docs/observability.md](docs/observability.md#finding-out-why-something-is-stuck)).
- `findNearest` of Firestore's server SDKs returns the nearest stored vectors, and `nearest`
  does in the Data API ([docs/data-api.md](docs/data-api.md#nearest-vectors)). The bridge
  copies vectors as vectors. It wrote them as a map that no SDK reads as one: a
  document that was mirrored so is right after its next write in Firestore.
- `flyerbase storage check` compares files with what is recorded of them, for after a restore,
  and `flyerbase log restore` says of when the restored documents are. A runbook, tried in CI,
  builds a whole environment again after its region is lost
  ([docs/operations.md](docs/operations.md#a-whole-region-lost)).
- A data warehouse can be kept current with the changes of chosen collections: a tested script
  loads them from the archive into DuckDB, with the values before and after, their types and
  who made the change ([docs/warehouse.md](docs/warehouse.md)).
- An index with an `arrayConfig` entry is built now and keeps `array-contains` with an order
  and a limit fast on large collections. Index files that have such entries get these
  indexes by themselves, which takes space and adds to each write that changes the array
  or the index's fields ([docs/data-api.md](docs/data-api.md#queries)).
- Runbooks for raising NATS, Postgres, Knative, the gateway, Keycloak and cert-manager, and
  for changing passwords and keys, with what clients see meanwhile. NATS, Postgres and the
  database password are changed under load in the upgrade test
  ([docs/upgrades.md](docs/upgrades.md)).
- Traces and metrics can go to Google Cloud, Grafana Cloud or another service that takes OTLP,
  through a collector with a tested configuration: `deploy/observability/collector`, and
  `otlpMetrics` in the chart ([docs/observability.md](docs/observability.md#sending-traces-and-metrics-elsewhere)).
- Firestore's server SDKs get real create, update and read times, equal to the server
  timestamps of the same write, and take them as a precondition
  ([docs/firestore-api.md](docs/firestore-api.md#how-it-maps)).
- A query that orders or filters by one field gets its index by itself on a large
  collection, and `fieldOverrides` in the index file are read
  ([docs/data-api.md](docs/data-api.md#queries)).
- A new function gets its first event within seconds of being ready, and a deleted one no
  longer raises an alert about events given up on for a minute or more.
- A Function with a `storage` trigger can run when a file is deleted, with
  `events: [deleted]` ([docs/functions.md](docs/functions.md#files)).
- `flyerbase projection copy` builds a copy of the database as it was at a chosen time beside
  the live one, `diff` lists what is different now, and `copy-back` writes chosen documents
  back as ordinary changes ([docs/projections.md](docs/projections.md#a-copy-of-an-earlier-time)).
- `values-zones.yaml` keeps the copies of each service, of Postgres and of NATS in different
  zones, and draining a node takes one copy of a service at a time
  ([docs/operations.md](docs/operations.md#a-lost-zone)).
- Several composite indexes serve a query together, as in Firestore, and
  `flyerbase indexes check` says which of an app's queries the declared ones don't serve
  ([docs/data-api.md](docs/data-api.md#queries)).
- `flyerbase indexes list` and `wait` show whether each composite index is ready, so that
  a pipeline can wait for it. A changed index file takes effect without a restart, and what
  is taken out of the file is dropped from the database
  ([docs/data-api.md](docs/data-api.md#queries)).
- An environment on your own domains over HTTPS, set up from the chart's values
  ([docs/edge.md](docs/edge.md#your-own-domains)).
- `timeout` of a `Function`: up to 10 minutes for an event or a request
  ([docs/functions.md](docs/functions.md#timeouts)).
- Hooks, tokens and imported rules know which SAML or OIDC provider somebody came through,
  and the attributes that you choose
  ([docs/auth-api.md](docs/auth-api.md#which-provider-somebody-came-through)).
- `flyerbase providers` keeps one SAML or OIDC provider per customer in a Keycloak realm
  as a file says ([docs/auth-api.md](docs/auth-api.md#a-provider-for-each-customer)).
- `flyerbase realm apply` makes a Keycloak realm, also one that is in use, have what a file
  says ([docs/auth-api.md](docs/auth-api.md#a-realm-as-code)).
- A chart for the identity provider, `flyerbase-identity`: two Keycloaks or more that take
  over each other's sign-ins, a realm for each environment from a file, and the database
  with its backup ([docs/identity-provider.md](docs/identity-provider.md)).
- `cloudIdentity` of a `Function`: the cloud's credentials for its own service account,
  where the operator allows it ([docs/functions.md](docs/functions.md#a-cloud-identity)).
- Alerts for a commit log without a leader, reads that fall behind, Postgres, services that
  answer with errors, failed events, waiting tasks, late schedules and certificates, each
  with a runbook ([docs/observability.md](docs/observability.md#alerts)). They can be sent
  to a webhook or Slack, and there is a Grafana dashboard.
- A CI job can publish and roll back flag sets with `flyerbase config -url`, with no key for
  NATS ([docs/config.md](docs/config.md#publishing-from-ci)). `flyerbase deployers` lists the
  credentials that can only deploy, and
  [docs/projects.md](docs/projects.md#deploy-from-ci) says what each lets its holder reach.
- The rollouts service takes requests at its Service only with a deploy token, which lets a CI
  job move the targets it was given. Operators use port 8283 of the pod
  ([docs/rollouts.md](docs/rollouts.md#who-may-start-a-rollout)).
- `flyerbase functions deploy` makes a namespace's Functions match a codebase's files, with
  `-dry-run` and `-prune`, and the bridge kit writes these files from the code of a
  Firebase functions codebase. `onRequest` functions run unchanged too
  ([Deploy a whole codebase](docs/functions.md#deploy-a-whole-codebase)).
- Many functions can share one build from source (`source.codebase`), also one that starts at a
  repository's root, and a `Function` can say what its image runs (`command`). The bridge kit
  writes both for a Firebase codebase, and takes `onTaskDispatched` functions
  ([One build for many functions](docs/functions.md#one-build-for-many-functions)).
- The bridge kit runs and deploys `onMessagePublished` functions unchanged, on a topic's messages
  ([Run a Firebase function as it is](migrate/firebase-bridge/README.md#run-a-firebase-function-as-it-is)).
- The bridge kit gives a parameter that no `.env` file sets the default that the code declares
  (`defineInt("MIN", { default: 1 })`), in the options and in the function. Before, it counted as
  0 or empty, so a function could listen to the wrong database. A bucket's name that Flyerbase
  can't have is refused at once ([Deploy a whole codebase](migrate/firebase-bridge/README.md#deploy-a-whole-codebase)).
- `onCall` functions in the bridge kit also take callers with an ID token of Firebase Authentication
  (`FLYERBASE_FIREBASE_PROJECT`), and check App Check tokens (`FLYERBASE_FIREBASE_APP_CHECK`), so
  `enforceAppCheck` works ([Call it from your app](migrate/firebase-bridge/README.md#call-it-from-your-app)).
- `request.auth.token` of an `onCall` function has a caller's custom claims where Firebase has them, such as
  `request.auth.token.admin`, also for somebody who signed in with Flyerbase.
- `verifyIdToken` of the bridge kit takes the place of Firebase's in an `onRequest` function or a
  server of your own, for Flyerbase's and Firebase's tokens
  ([Check who calls](migrate/firebase-bridge/README.md#check-who-calls-an-onrequest-function)).
- `getAuth()` of the bridge kit looks after users from server code under Firebase's names, such as `createUser`,
  `setCustomUserClaims` and `deleteUser`, over the Auth API
  ([Look after users](migrate/firebase-bridge/README.md#look-after-users-from-server-code)).
- `getFunctions().taskQueue()` of the bridge kit adds tasks from server code to Flyerbase's queues, under Firebase's
  names for the functions ([Run it when a task is dispatched](migrate/firebase-bridge/README.md#run-it-when-a-task-is-dispatched)).
- `@flyerbase/web` and `@flyerbase/web-firestore` have `limitToLast`, `endBefore` and `endAt`, and a
  query can start or end at a document on screen, so a chat shows its newest and pages back
  ([sdk/web/README.md](sdk/web/README.md)).
- Snapshots of `@flyerbase/web` and `@flyerbase/web-firestore` have `ref` and `forEach`, documents have
  `collection()`, collections have `parent`, and a listener's changes have `oldIndex` and `newIndex`,
  as Firebase's have.
- Listeners of `@flyerbase/web` show the writes of a batch at once, as Firebase's do, and take them back if the
  server refuses it. They used to wait for the server.
- Batches and transactions of `@flyerbase/web` go into the client's cache. Before, a change made offline to a
  document that a batch had just written was refused once it was sent.
- The cache of `@flyerbase/web` took a document that left a live list, such as a task that was done, for a
  deleted one: offline it was gone, and a change to it was refused later. It also kept what others had
  written out of a document after an `update()`. It reads such documents again now.
- `refEqual()`, `queryEqual()` and `snapshotEqual()` in `@flyerbase/web`, as Firebase has them, for a hook that
  listens again only when its query is another one. They also compare what `@flyerbase/web-firestore` hands out.
- Listeners of `@flyerbase/web` with a cache show what was seen last, and your own writes, when the page is
  opened without a network; before, they stayed silent until the server answered. A query read from the
  cache has the documents that wait to be sent, too.
- `withConverter` and `add` in `@flyerbase/web` and `@flyerbase/web-firestore`: typed documents, also with a
  converter that was written for Firebase ([how they work](sdk/web/README.md#an-apps-own-objects)).
- `@flyerbase/web` has `serverTimestamp()`, `increment()`, `arrayUnion()`, `arrayRemove()`, `deleteField()`
  and `set` with `merge` or `mergeFields`, and `@flyerbase/web-firestore` takes them on both sides
  ([how they work](sdk/web/README.md#counters-lists-server-times-and-merges))
- The Go SDK reads and writes times, bytes, places and references as such, also in filters. A server that
  read a document and wrote it back turned them into plain texts for every other SDK. In `Snapshot.Data` a
  time is a `time.Time` now ([their types in Go](docs/sdk-go.md#times-bytes-places-and-references))
- An app that switches between Firestore and Flyerbase with `@flyerbase/web-firestore` gets times,
  places, bytes and references in the same form from both, as `@flyerbase/web`'s classes, and may
  write Firebase's to either. The Firestore side gave plain texts before; pass `fromFirestore` to keep them
- The bridge kit's backfill and checks also run against `flyerbase-emulator`, to try the copy of a Firebase project
  before there is a cluster
  ([Try the copy on your computer](migrate/firebase-bridge/README.md#try-the-copy-on-your-computer)).
- `PubSub` of the bridge kit publishes from server code to Flyerbase's topics, like the one of `@google-cloud/pubsub`
  ([Move a Pub/Sub topic](docs/migrating-from-firebase.md#move-a-pubsub-topic)).
- `getStorage()` of the bridge kit reads and writes Flyerbase's files from server code, with the calls of
  `firebase-admin/storage` ([Read and write files](migrate/firebase-bridge/README.md#read-and-write-files)).
- A function that the bridge kit runs reads and writes Flyerbase's documents with its unchanged Admin SDK once
  `FLYERBASE_FIRESTORE_URL` is set, also through `event.data.ref`
  ([Read and write documents](migrate/firebase-bridge/README.md#read-and-write-documents)).
- The bridge kit and `@flyerbase/web` can be loaded with `require` from Node.js 22.12 on, and compile in the codebase
  that `firebase init functions` makes
  ([Install the kit](migrate/firebase-bridge/README.md#install-the-kit)).
- One command runs a whole Firebase functions codebase on your computer beside `flyerbase-emulator`, where
  `connectFunctionsEmulator` finds it, and takes changed code by itself
  ([Try a whole codebase on your computer](migrate/firebase-bridge/README.md#try-a-whole-codebase-on-your-computer)).
- So do functions of the 1st generation (`firebase-functions/v1`), for documents, files, topics,
  schedules, tasks and calls
  ([Functions of the 1st generation](migrate/firebase-bridge/README.md#functions-of-the-1st-generation)).
- A function on a document takes all of Firebase's path patterns: `{path=**}/comments/{id}` for a
  collection at any depth, and `users/{uid=a*}`, whose `a*` was ignored without an error before
  ([Triggers](docs/functions.md#triggers)).
- Firebase functions that ask who changed a document (`onDocumentCreatedWithAuthContext` and its
  like) run and deploy unchanged
  ([Who made the change](migrate/firebase-bridge/README.md#who-made-the-change)).
- Schedules of Firebase functions can be written in more words, such as `1 of month 00:00` or
  `every 1 hours from 08:00 to 16:00` ([Deploy a whole codebase](migrate/firebase-bridge/README.md#deploy-a-whole-codebase)).
- `flyerbase functions secrets` sets, lists and deletes the secrets of a codebase's functions, as
  Firebase's command does, and starts the functions again that use one. `flyerbase deploy` reads
  `.env` and `.env.{environment}` ([Secrets](docs/functions.md#secrets)). A deploy is refused while
  a secret that a function needs isn't set.
- `flyerbase deploy` also takes the folder of an app on a hosted Flyerbase to its beta, with the
  key in that folder ([To the hosted Flyerbase](docs/deploy.md#to-the-hosted-flyerbase)).
- The Environment controller can keep the secrets of an app for a dashboard, which can set, list
  and delete them but never read a value. Off until `deploy/environments/secrets` is installed
  ([Secrets of an app](docs/projects.md#secrets-of-an-app)).
- It can also give a dashboard the last lines that an app's functions wrote. Off until `deploy/environments/logs` is
  installed ([Logs of an app's functions](docs/projects.md#logs-of-an-apps-functions)).
- `flyerbase functions secrets` works in the folder of a hosted app too: `set` and `destroy` wait for a yes in the browser.
- The Environment controller can run an app's `onCall` and `onRequest` functions in a sandbox, at `/functions/{name}` of
  its address. Off until it has an image for them (`-app-functions-image`,
  [Functions of an app](docs/projects.md#functions-of-an-app)).
- The file of `flyerbase projects export` has the app's indexes too, which were left out.
- A `Function` can start when somebody signs up or is deleted (`trigger.user`), but not for users who
  are imported. The bridge kit runs and deploys `auth.user().onCreate` and `onDelete` on it
  ([Users](docs/functions.md#users)).
- The bridge kit runs and deploys blocking functions (`beforeUserCreated`, `beforeUserSignedIn`) as
  hooks of the Auth API. A hook can also set the user's name, block them, and give claims for one
  session, and it hears the caller's address and browser
  ([Run a blocking function](migrate/firebase-bridge/README.md#run-a-blocking-function)).
- A site's rewrite to a function takes the function's name on Firebase, and the form with
  `functionId`, so that `firebase.json` stays as it is.
- A public function can have the name that its callers know, such as `placeOrder` (`http.name`).
  The bridge kit sets it, so an app moved from Firebase goes on calling its functions by the
  same names ([Public functions](docs/functions.md#public-functions)).
- `flyerbase-emulator` can run the whole stack: `-auth` serves the Auth API, with a call that
  signs a test's users in, and `-functions` and `-function` start functions and bring them
  their events ([The whole stack on one machine](docs/local-stack.md)).
- Jobs: containers that run to their end, for up to a day, started, watched and canceled
  with the Data API, with an event when a run has ended. Off until `jobs.enabled` in the
  chart's values ([docs/jobs.md](docs/jobs.md)).
- A `vectorConfig` entry of `firestore.indexes.json` makes `findNearest` fast: 0.03 s instead of
  3.8 s over 10,000 vectors, with the same answer. It needs pgvector in Postgres
  ([data-api.md](docs/data-api.md#nearest-vectors)).
- The comparison of Firestore with Flyerbase before a switch no longer holds a whole
  collection in memory: ten million documents take 4 minutes and 144 MB on Flyerbase's side
  ([figures](migrate/firebase-bridge/README.md#time-and-memory-for-ten-million-documents)).
- Strong reads ask the commit log once instead of twice, and reads that come at the same time
  share the answer.
- The Firebase bridge mirrors a transaction once for all of its triggers in an instance, not
  once for each. In transactions of five, one machine took about 760 documents a second
  instead of 270 ([figures](migrate/firebase-bridge/README.md#how-fast-it-is)).
- The bridge's backfill copies 20 documents in one transaction (`perTransaction`), which is
  nearly five times as fast on one NATS server: 886 documents a second instead of 184
  ([figures](migrate/firebase-bridge/README.md#how-long-it-takes)).

### Fixed

- `flyerbase repair` restores times, bytes, places and references as such, sees when a bad revision
  lost only their types, and keeps large whole numbers exact. It wrote plain texts in their place
  ([what it does](docs/repair.md#what-it-does))
- The function templates can write times, bytes, places and references: `get` gives their `types`, and `set` and
  `update` take them ([how](docs/functions.md#times-and-bytes-in-a-document)). A document that a
  function read and wrote back had plain texts in their place
- Agents can write times, references, bytes and places: `data_create` and `data_update`, built in and over
  MCP, take `types`. A date that an agent wrote was plain text for an app's SDK
  ([the tools](docs/agents.md))
- The Auth API asks an identity provider for its keys again after 10 minutes. It kept a key
  that the provider had withdrawn until it saw a new one or restarted.
- Listing the collections below a document (`GET /v1/collections`, `listCollections` of
  Firestore's server SDKs) took longer the more documents the database had. It takes a
  few milliseconds now, however many there are.
- A Firestore commit of more than 64 KiB failed with `UNKNOWN` if the gateway first tried a
  replica that had just died. It says `UNAVAILABLE` now, and Firebase's server SDKs send
  the commit again by themselves.
- An update of one field inside a map, such as `update({"address.city": "Oslo"})` of the web and
  Go SDKs, a function or an agent's `data_update`, removed the field instead of changing it. It
  changes it now, with the clients you have: only the Data API needs the new version. Fields
  lost that way can be read from the document's history.
- The Firebase bridge's `rewriteCollection`, which changes download URLs in documents, turned the times,
  bytes, places and references of each document it rewrote into maps. They stay now
- The bridge's Storage mirror wrote an object named like `a/../b.png` over `b.png`. Such a name fails
  now, and the marker of an empty folder no longer does
- A query without a `limit` in `@flyerbase/web`, and so behind `@flyerbase/web-firestore`, stopped at
  100 documents without saying so. `get()` and `onSnapshot()` have every match now, as in Firestore, and
  a `limit` may be above 1000. Rules see no `context.limit` for a query without one. `limit(0)` and a
  filter on `undefined` are refused
- A listener of `@flyerbase/web` could say twice that a document was removed, or that one it had not
  shown was modified. `changes` are now always those since the last call, also after a reconnect
- Of a query with range filters on fields it doesn't order by, those fields are ordered by name and in the
  direction of the last `orderBy`, as in Firestore. It was the filters' order, always ascending. A
  composite index declared for such a query may need the new order
- Adding to or removing from a list with `arrayUnion` or `arrayRemove`, with Firebase's SDKs too, turned the
  timestamps, references and other typed values that were in the list into plain text. They stay what they
  are. An element of `arrayUnion` in the Data API may have types now
- Any other large request that met a dead replica got a `507`, which also means that the storage
  is full. It gets a `503` now that says it can be sent again.
- The reverse bridge of a Firebase migration, when it keeps transactions whole, never wrote a document back
  that holds a reference. It does now.
- Services notice within 30 seconds that a NATS or Postgres server is gone without a word, as
  when its machine or zone fails. They waited up to 6 minutes for NATS and 15 for Postgres.
- The data service no longer hangs when its start fails: an index build that waited for an
  old session kept the process there, neither serving nor starting again, and `helm upgrade`
  ran into its time limit. A lost answer of NATS no longer ends a service's start at all.
- `flyerbase-emulator` starts a function and its own Postgres at a port that other programs don't
  get by chance. Before, one could take it first, and the function never heard of an event.
- Reading the history of a flag set, a site or a user's messages right after a change could fail
  on a NATS cluster with "no responders". It is read again now.
- After an upgrade, documents are written to the projection while missing indexes are built.
  Before, they waited for the builds, and a start beside a long reader such as `pg_dump`
  held up everyone's reads. An index whose build was cut off by a restart is always built
  again. Before, a service that started in the same moment could take it for finished.
- A new `auth.config` in the chart's values restarts the Auth API. Before, it kept the old
  one until something else restarted it, so whoever was taken out of it kept their access.
- With more than one replica that materializes, as in the chart, a composite or
  single-field index on a database in use was never built, and Postgres couldn't clean up
  old rows while the replicas ran. Both work now, without a step by hand.

### Not there yet

- Manifests for the rollouts service and identity that don't name this project's hosts,
  and the checker's image.
- Load tests on a cluster of several machines.
