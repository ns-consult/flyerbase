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
