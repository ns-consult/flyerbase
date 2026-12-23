# Firebase Android SDK against flyerbase-firestore

A smoke test of the unchanged Android SDK (`firebase-firestore`) over gRPC:
writes and reads, queries with a cursor and a count, contending
transactions, and a listener with local writes. [Robolectric](https://robolectric.org)
runs the SDK on the JVM, so it needs no phone emulator, only the Android SDK
(`ANDROID_HOME`), Gradle 8.14 and Go.

```sh
test/firebase-android/run.sh
```

CI runs it in the `Firebase mobile SDKs` workflow
([`firebase-mobile.yml`](../../.github/workflows/firebase-mobile.yml)).
