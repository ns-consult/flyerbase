# Firebase SDKs against flyerbase-firestore

The Firebase SDKs, unchanged, against the Firestore-compatible endpoint
([docs/firestore-api.md](../../docs/firestore-api.md)), as CI runs them
(job `firebase-sdks`):

| Suite | SDK | Protocol |
|---|---|---|
| `admin.test.mjs` | `firebase-admin` | gRPC |
| `contention.test.mjs` | `firebase-admin`, many transactions on one document | gRPC |
| `list-rules.test.mjs` | `firebase/firestore`, under an imported ruleset | gRPC |
| `hidden.test.mjs` | the same, holding documents that the rules hide from a query | gRPC |
| `server.test.mjs` | `firebase-admin`, without emulator mode | gRPC |
| `client.test.mjs` | `firebase/firestore` in Node | gRPC |
| `lite.test.mjs` | `firebase/firestore/lite` | REST |
| `browser.test.mjs` | `firebase/firestore` in Chromium | WebChannel, streaming and long polling |
| `tokens.test.mjs` | the Node client and lite, with no token or a bad one | gRPC and REST |
| `cluster.test.mjs` | `firebase-admin`, while replicas go away | gRPC |
| `dead.test.mjs` | `firebase-admin`, while a dead replica still gets requests | gRPC |

[Where each suite runs](../../docs/firestore-api.md#sdk-suites) is in the endpoint's page.
`admin-app.mjs` and `client-app.mjs` set the SDKs up: as for the Firestore emulator, or
with `FLYERBASE_HOST` as in production.

Run them locally against `flyerbase-emulator`:

```sh
go build -o /tmp/fbemu ./cmd/flyerbase-emulator
/tmp/fbemu -pg "$FLYERBASE_TEST_PG" -rules internal/firestoreapi/testdata/ruleset \
  -types notes=Doc,cities=Doc,counters=Doc,rooms=Doc \
  -firestore 127.0.0.1:8091 -firestore-http 127.0.0.1:8092 &
cd test/firebase-sdks && npm ci && npx playwright install chromium && npm test
```

`FIRESTORE_EMULATOR_HOST` and `FIRESTORE_REST_HOST` move the endpoint for the
Node suites; the browser suite uses 127.0.0.1:8092.

## Queries under imported rules

`list-rules.sh` imports `list-rules/firestore.rules` and runs `list-rules.test.mjs` and `hidden.test.mjs`
under it: `getDocs`, a count and a listener for each kind of list rule. `list-rules.test.mjs`
passes against Firebase's own emulator too, with the same rules, so it expects what
Firestore does. Run it there with `FIRESTORE_EMULATOR_HOST` and `PROJECT` set after
changing it.

```sh
createdb list_rules
./list-rules.sh 'postgres://localhost/list_rules?sslmode=disable'
```

## Without emulator mode

`server.sh` runs the suites as in production: `flyerbase-firestore` without `-emulator`,
TLS in front, and tokens from the Auth API that the Data API verifies. The Admin suite
sends a workload's token
([docs/firestore-api.md](../../docs/firestore-api.md#a-server-with-the-admin-sdk)), the
others that of a signed-in user. `server.test.mjs` lets calls, a transaction and a
listener go on past the end of their tokens, and tries credentials that must be
refused. `SUITES="lite.test.mjs"` runs only what it names, and `LAG=1` makes the
projection lag behind the log.

```sh
npm ci
createdb server   # its own database: the script starts with an empty log
./server.sh 'postgres://localhost/server?sslmode=disable'
```

## On a cluster

`cluster.sh` (workflow `firebase-cluster`, when the endpoint or its way to it changes,
and every night) installs an env from the chart in the local cluster and runs the suites
through the gateway, against the env's host over TLS. The endpoint has three replicas,
the commit log three copies, and no process has `-emulator`. It runs the suites while
one replica is deleted, then `cluster.test.mjs`, in which a transaction must commit after
every replica that it could have read on is gone, and then the suites again with each
batch of the projection 0.3 s late ([`lag.sql`](lag.sql)).

```sh
WITHOUT="knative seaweedfs gvisor agent_sandbox registry" make dev-up
hack/e2e-images.sh firebase
(cd test/firebase-sdks && npm ci && npx playwright install chromium)
test/firebase-sdks/cluster.sh
```

## Three replicas, one killed

`replicas.sh` (CI job `firebase-sdks-replicas`) runs the same suites through
three `flyerbase-firestore` replicas on 127.0.0.2-4, sharing transactions in
NATS and forwarding each other's WebChannel sessions, behind Envoy on
127.0.0.1:8091 and :8092. [`envoy.yaml`](envoy.yaml) balances each request
the way the gateway's routes do (`deploy/gateway/env`). A few seconds into
the run it kills one replica with `SIGKILL`; the log says when
(`KILL_AFTER` sets it).

Before that, `dead.test.mjs` sends small commits and ones of 9 MiB through :8093, where
every second request first meets a replica that isn't there.

If the killed replica had saved a commit but not answered yet, the SDK can't
know, and sends the write or runs the transaction again, as it does against
Firestore. The tests accept such a repeat only if the kill came while they ran
([`repeats.mjs`](repeats.mjs)), and the counters stay exact because each
transaction checks whether it was already saved.

```sh
npm ci
ENVOY=$(which envoy) ./replicas.sh "$FLYERBASE_TEST_PG"   # or Envoy in Docker
```
