# Apply a rule to a collection wherever it is

`match /{path=**}/items/{item} { allow read; }` is how Firestore's rules open every `items` collection, however deep it is. `flyerbase rules import` counts it as translated, but the ruleset then covers only a top-level `items`. A read of `partners/gold/items/acme` is refused, with "no match statement covers" it.

An imported rule like this one now covers `items` at every depth: `items/a`, `partners/gold/items/acme` and deeper. It covers no other collection, and no collection inside an `items` document.

If a second match covers the same document, such as `match /partners/{p}/items/{item}`, both count, and either can allow the request. `path` has the value that Firestore gives it, and so do the other names in the match.

This is about reading, writing and listing one collection. A query over all collections with the name `items` is refused as today. Rulesets that were imported before need a new import, and the docs say so.
