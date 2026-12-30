# Ask the rules about a document that isn't there

A visitor whom the rules refuse can still find out whether a document exists. `getDoc` of Firebase's web SDK opens a listener, and Flyerbase's Firestore endpoint answers it with "doesn't exist" for a missing document without asking the rules. Firestore answers `permission-denied`.

A listener on one document over the Firestore endpoint asks the imported rules now, as a `get` of a missing document, where `resource` is `null`:

- If the rules refuse, the listener ends with `permission-denied`. That includes a path that no rule matches.
- If they allow it, such as with `allow read: if resource == null || resource.data.open == true`, the document "doesn't exist", and the listener reports it once somebody makes it.
- When a document that a listener shows is deleted, the rules are asked again. If they refuse, the listener ends with `permission-denied`, else it reports the delete.
- When somebody makes the document while a listener waits for it, and the rules refuse the new one, the listener ends with `permission-denied`.
- Other listeners on the same connection go on.
- With `Bearer owner` in the emulator, and for a server that may do everything, nothing changes.

It holds for gRPC and for the browser's connection, and for a listener that comes back after a break. Listeners on queries stay as they are. So do rulesets that weren't imported, and the Data API's own requests and listeners.

This is [#1444](https://github.com/ns-consult/flyerbase/issues/1444).
