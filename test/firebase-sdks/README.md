# Firebase SDKs against flyerbase-firestore

The Firebase SDKs, unchanged, against the Firestore-compatible endpoint
([docs/firestore-api.md](../../docs/firestore-api.md)), as CI runs them
(job `firebase-sdks`):

| Suite | SDK | Protocol |
|---|---|---|
| `admin.test.mjs` | `firebase-admin` | gRPC |
| `list-rules.test.mjs` | `firebase/firestore`, under an imported ruleset | gRPC |
| `server.test.mjs` | `firebase-admin`, without emulator mode | gRPC |
| `client.test.mjs` | `firebase/firestore` in Node | gRPC |
| `lite.test.mjs` | `firebase/firestore/lite` | REST |
| `browser.test.mjs` | `firebase/firestore` in Chromium | WebChannel, streaming and long polling |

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

`list-rules.sh` imports `list-rules/firestore.rules` and runs `list-rules.test.mjs`
under it: `getDocs`, a count and a listener for each kind of list rule. The test file
passes against Firebase's own emulator too, with the same rules, so it expects what
Firestore does. Run it there with `FIRESTORE_EMULATOR_HOST` and `PROJECT` set after
changing it.

```sh
createdb list_rules
./list-rules.sh 'postgres://localhost/list_rules?sslmode=disable'
```

## The Admin SDK without emulator mode

`server.sh` runs the Admin suite as an app's server runs in production
([docs/firestore-api.md](../../docs/firestore-api.md#a-server-with-the-admin-sdk)):
`flyerbase-firestore` without `-emulator`, TLS in front, and tokens from the Auth API
that the Data API verifies. Then `server.test.mjs` lets calls, a transaction and a
listener go on past the end of their tokens, and tries credentials that must be
refused.

```sh
npm ci
createdb server   # its own database: the script starts with an empty log
./server.sh 'postgres://localhost/server?sslmode=disable'
```

## Three replicas, one killed

`replicas.sh` (CI job `firebase-sdks-replicas`) runs the same suites through
three `flyerbase-firestore` replicas on 127.0.0.2-4, sharing transactions in
NATS and forwarding each other's WebChannel sessions, behind Envoy on
127.0.0.1:8091 and :8092. [`envoy.yaml`](envoy.yaml) balances each request
the way the gateway's routes do (`deploy/gateway/env`). A few seconds into
the run it kills one replica with `SIGKILL`; the log says when
(`KILL_AFTER` sets it).

If the killed replica had saved a commit but not answered yet, the SDK can't
know, and sends the write or runs the transaction again, as it does against
Firestore. The tests accept such a repeat only if the kill came while they ran
([`repeats.mjs`](repeats.mjs)), and the counters stay exact because each
transaction checks whether it was already saved.

```sh
npm ci
ENVOY=$(which envoy) ./replicas.sh "$FLYERBASE_TEST_PG"   # or Envoy in Docker
```
