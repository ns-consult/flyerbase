# Import rules that ask whether a document is there

In Firestore, `allow get: if resource == null || resource.data.owner == request.auth.uid` lets anybody ask for a document that isn't there. Many apps look that way whether a name is still free. The imported rule says no. The other way around, `allow get: if resource != null` says yes to a missing document, where Firestore says no.

When a `get` is about a document that isn't there, an imported rule now decides as Firestore does. `resource == null` is true and `resource != null` false, however they are written: with `!`, in a function, on either side of `||` and `&&`, or as the condition of `? :`. Everything that looks into `resource` is an error and so never lets anybody in by itself: `resource.data`, also when it is compared with `null`, `resource.data.get('x', 'a')`, `resource.id`, and what is inside a `!`.

The same goes for a `create`, where `resource` is null as well. Today `resource.data == null`, `resource.data.get('x', 'a') == 'a'` and `resource.id == 'p1'` let a create through that Firestore refuses.

`flyerbase rules replay` shows it: a case whose `get` names a document that isn't among its `documents` agrees with what `flyerbase rules record` got from Firestore's emulator.

Decisions about documents that are there stay as they are, and so do `list`, `update` and `delete`. The Data API still answers 404 for a missing document before it asks any rules.
