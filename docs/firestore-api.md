# Firestore-compatible endpoint

`flyerbase-firestore` serves `google.firestore.v1.Firestore` in front of the
Data API and realtime gateway, so that an app built on the Firebase SDKs
moves to Flyerbase by changing the SDK's host setting, not its code
(epic #327). It speaks:

- **gRPC**, used by the Admin SDKs, the Android and Apple SDKs, and the web
  SDK in Node.
- **REST**, the HTTP mapping of the same API, used by `firebase/firestore/lite`
  and the browser SDK's one-shot calls.
- **WebChannel**, used by the browser SDK for its Listen and Write streams.

```sh
flyerbase-firestore -flyerbase http://flyerbase-data:8080 -realtime http://flyerbase-realtime:8080 \
  -grpc :8091 -http :8092
```

`-realtime` defaults to the `-flyerbase` URL, which suits `flyerbase-emulator`.
In the env chart, set `firestore.enabled` (one replica until #324).

Point the SDKs at it as you would at the Firestore emulator:
`FIRESTORE_EMULATOR_HOST=host:8091` for Admin and server SDKs,
`connectFirestoreEmulator(db, host, 8092)` on the web, and `useEmulator` on
Android and Apple platforms. Production hosts use the SDKs' host and TLS
settings instead.

## Credentials

The service forwards the caller's `Authorization` header to Flyerbase as it
is. The Data API and realtime gateway verify Flyerbase tokens, and Firebase ID tokens once
issue #323 lands. `-emulator` adds the Firebase emulators'
convention: `Bearer owner`, which the Admin SDKs send to an emulator,
becomes an admin. Use it only locally, behind `flyerbase-emulator`.

## How it maps

Writes read the documents they touch, apply Firestore's semantics (masks,
field transforms, preconditions), then commit whole documents with
`ifVersion`, so a concurrent change aborts and the SDK retries. Firestore's
types that JSON can't carry are kept in a `_fstypes` field until ADR-0016's
`types` map is built (#317). Update times come from the commit log sequence.
Queries map to `/v1/query`, listeners to `/v1/listen`.

## Not yet

OR filters and document ID filters (#319), quoted field paths (#320),
server-side aggregations (#321), more than one replica (#324),
`listCollections`, `listDocuments` and `BatchWrite`. The conformance suite
(#325) tracks what passes.
