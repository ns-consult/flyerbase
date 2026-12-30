# See what changed inside a map in imported rules

A rule can allow a change to one part of a map only: `request.resource.data.settings.diff(resource.data.settings).affectedKeys().hasOnly(['theme'])`. `flyerbase rules import` translates `diff()` for the whole document alone, and drops every other one.

It now translates `diff()` between any two maps of these: the stored or the new document, a map at any depth in one of them, a document that `get()` reads or a map in it, and a map claim. Each can be `get('settings', {})`, so that a document without the field works.

- `affectedKeys()`, `addedKeys()`, `removedKeys()`, `changedKeys()` and `unchangedKeys()` can be used with `hasOnly`, `hasAll`, `hasAny` and `in`, as they can for the whole document.
- `new.diff(old)` counts from `old` to `new`: a key that only `new` has was added.
- Values are the same if Firestore's `==` says so, at any depth: 1 and 1.0 are, two lists in another order aren't. An entry that is `null` on one side and missing on the other is a change.
- If one side is missing, or isn't a map, that part of the rule is an error. It lets nobody in, also with `!` before it. With `get('settings', {})` on both sides, two documents without the field have no change.

A list query under such a rule gives only documents that the rule allows, or is refused. A rule with `request.resource.data.diff(resource.data)` keeps its translation and its answers.

This is part of [#1184](https://github.com/ns-consult/flyerbase/issues/1184). It builds on `read-an-entry-of-a-list-in-imported-rules`, which changes the same files.
