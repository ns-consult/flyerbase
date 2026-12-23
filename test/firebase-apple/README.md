# Firebase Apple SDK against flyerbase-firestore

The same smoke test as [the Android one](../firebase-android/README.md), for
the unchanged Apple SDK (`FirebaseFirestore` from `firebase-ios-sdk`). It runs
on macOS, where the SDK has the code it has on iOS, so it needs no
simulator, only Xcode 26.2 or later and Go.

```sh
test/firebase-apple/run.sh
```

CI runs it in the `Firebase mobile SDKs` workflow
([`firebase-mobile.yml`](../../.github/workflows/firebase-mobile.yml)).
