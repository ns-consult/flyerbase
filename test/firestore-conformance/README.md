# Firebase JS SDK conformance

The Firebase JS SDK's own Firestore integration tests, unchanged, against
`flyerbase-firestore` ([docs](../../docs/firestore-api.md#compatibility)).
Workflow `firestore-conformance.yml` runs them weekly (and on demand, for
any SDK tag): `firestore/lite` over REST, and the full SDK in Node over gRPC and in
Chromium over WebChannel, with the SDK's emulator settings. The run's summary has each suite's pass
rate and the failing tests.

`rules/` is open to anyone, as the Firestore emulator is with no rules, and
the emulator runs with `-types '*=Doc'` so every collection has that type.
Never use these outside a test.

Locally (Node 24, a few minutes to build the SDK):

```sh
go build -o /tmp/fbemu ./cmd/flyerbase-emulator
/tmp/fbemu -pg "$FLYERBASE_TEST_PG" -rules test/firestore-conformance/rules -types '*=Doc' \
  -project test-emulator -firestore 127.0.0.1:8091 -firestore-http 127.0.0.1:8092 &
git clone --depth 1 -b firebase@13.5.1 https://github.com/firebase/firebase-js-sdk /tmp/js-sdk
cd /tmp/js-sdk && yarn install --frozen-lockfile --ignore-engines
npx lerna run build --scope @firebase/firestore --include-dependencies
cp config/ci.config.json config/project.json && cd packages/firestore
export FIRESTORE_TARGET_BACKEND=emulator FIRESTORE_EMULATOR_PROJECT_ID=test-emulator
FIRESTORE_EMULATOR_PORT=8092 TEST_PLATFORM=node_lite npx vitest run --project=node test/lite \
  --reporter=json --outputFile=/tmp/lite.json
FIRESTORE_EMULATOR_PORT=8091 npx vitest run --project=node test/integration \
  --reporter=json --outputFile=/tmp/node.json
npx playwright install --with-deps chromium
FIRESTORE_EMULATOR_PORT=8092 npx vitest run --project=browser test/integration \
  -t '^(?!.*(multi-db when online|SDK orders query the same way online and offline))' \
  --reporter=json --outputFile=/tmp/browser.json
node ~/flyerbase/test/firestore-conformance/summarize.mjs lite=/tmp/lite.json node=/tmp/node.json \
  browser=/tmp/browser.json
```
