# Import Firebase's Storage rules

`flyerbase rules import` translates Firestore's rules. A `storage.rules` file ends in "no allow statements for cloud.firestore found", so every rule on files has to be translated by hand, and nothing says whether the result lets in more people than before.

`flyerbase rules import -out files/ storage.rules` now makes a ruleset from a `service firebase.storage` block, with the same report and `-min-coverage` as for Firestore. `flyerbase-rules -rules files/ -imported` serves it, and `flyerbase-storage -firebase-ruleset files/` asks it about each file.

It translates `match` paths with `{name}` and `{name=**}`, the bucket's name, `request.auth` with uid and claims, `request.resource.size`, `.contentType` and `.name`, the same on `resource`, `request.time`, comparisons, `in`, `&&`, `||`, `!`, functions and `let`, also inside a `match`. The rest is `false`, and the report names its line, so the ruleset is never wider than the file.

- As on Firebase, an upload is a `create`, also over a file that is there. `resource` is that file then, and `null` for a free name. `update` is only for changes of a file's metadata, so it never allows an upload. `write` is `create`, `update` and `delete`.
- On a delete `request.resource` is `null`. `allow write: if request.resource.size < 10` refuses it, and with `request.resource == null ||` before that it goes through.
- `get` is for one file, `list` for a file in a listing, and `read` for both. In a listing `resource` is `null`, and the part of a path that the file's own name would fill isn't there, so a `list` rule that compares it says no.
- If several `match` blocks fit, one that allows is enough. Where none fits, the answer is no.
- `{rest=**}` fits any number of parts, also none. It is a path and no text, so `rest == 'a/b'` is a no.
- The project's workloads may do everything, unless the import had `-no-workloads`.

A rule that asks for something that isn't there, such as a missing claim, says no. A file with both services is imported for Firestore, with the other one named as skipped, as today. Rulesets written by hand decide as before. The guides stop saying that Storage rules are translated by hand.

This is part of [#1200](https://github.com/ns-consult/flyerbase/issues/1200). It builds on `name-the-parts-of-a-files-path-in-rules`, which changes the same files.
