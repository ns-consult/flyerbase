# Try your app with its own rules on your computer

`flyerbase-emulator` runs an app on the Firebase SDKs on your computer. But it can't take the rules that `flyerbase rules import` made, so an app can't be tried with its own rules before it is moved.

`flyerbase-emulator -firestore-ruleset DIR -firestore 127.0.0.1:8080` now does that. `DIR` is what the import wrote. Documents, queries, listeners and transactions are then decided as `flyerbase-data -firestore-ruleset DIR` decides them. It takes the place of `-rules` and `-types`, and with one of them as well the emulator stops and says so.

Firebase's Admin SDKs count as the app's server there, so what they do isn't held by the imported rules, as on Firebase. An unsigned token of the Firebase emulators is the user it names, with its claims.

If `DIR` has no `paths.json`, or one that can't be read, the emulator stops at the start and says what is missing. Without the flag nothing changes.
