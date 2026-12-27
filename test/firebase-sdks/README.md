# Firebase SDKs against flyerbase-firestore

The Firebase SDKs, unchanged, against the Firestore-compatible endpoint
([docs/firestore-api.md](../../docs/firestore-api.md)), as CI runs them
(job `firebase-sdks`):

| Suite | SDK | Protocol |
|---|---|---|
| `admin.test.mjs` | `firebase-admin` | gRPC |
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
