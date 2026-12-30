# Run your Firebase rules tests on the emulator

An app with Firestore rules often has tests for them, made with `@firebase/rules-unit-testing`. They can't run on `flyerbase-emulator`: the library sends the rules to the emulator at the start and empties the database between tests, and both are answered with 501. It also expects gRPC and HTTP at one address.

With `FIRESTORE_EMULATOR_HOST` set to the emulator's `-firestore` address, such tests now run as they are.

- The address of `-firestore` answers gRPC and HTTP. `-firestore-http` works as before.
- `PUT /emulator/v1/projects/{project}:securityRules` with `{"rules": {"files": [{"name": "…", "content": "…"}]}}` imports the rules in `content` as `flyerbase rules import` does, and uses them from then on, with a 200. They take the place of the ones before for every project, and of `-firestore-ruleset`. The `name` can be missing.
- What the import can't translate is refused, as always. The emulator's log names each such place with its line.
- Rules that can't be read are a 400 with Firestore's form of an error, `{"error": {"code": 400, "message": "…", "status": "INVALID_ARGUMENT"}}`. The message has the line. So is a body that isn't JSON, and one with no file or more than one. The rules before stay in use.
- `DELETE /emulator/v1/projects/{project}/databases/(default)/documents` deletes every document, also in subcollections, and answers 200 once a read finds none of them. Listeners see the documents go. Files stay.
- Listeners that are open when the rules change are decided by the new rules.

An emulator that was started with `-rules` answers the `PUT` with a 400 that says to start it with `-firestore-ruleset`. The service for production, `flyerbase-firestore`, has neither address.

The docs show the two lines that a project's test script needs, and say what still differs: Firestore refuses a query that could give a document that the rules refuse, and Flyerbase may answer it with the allowed ones only. Tests of Storage rules aren't part of this.

This is part of [#1196](https://github.com/ns-consult/flyerbase/issues/1196).
