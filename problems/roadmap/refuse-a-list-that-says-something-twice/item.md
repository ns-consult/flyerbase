# Refuse a list that says something twice, as Firestore does

Firestore rules check that a list has no repeats with `request.resource.data.tags.size() == request.resource.data.tags.toSet().size()`. `flyerbase rules import` counts such a rule as translated, but compares the list's size with itself. So `["a", "a"]` gets through, and nobody is told.

The import now translates the check so that both sides are what they are in Firestore: the list's length, and how many different values it has. `["a", "b"]` and `[]` are allowed, `["a", "a"]` is refused. That goes for a list in the new document, in the stored one and in one that `get()` reads, on either side of `==`, `!=`, `<`, `<=`, `>` and `>=`, also against a number.

Two values are the same when Firestore says so: `1` and `"1"` are two. Something that isn't a list is refused, as in Firestore.

Where the import can't do that, it drops the rule and names it in the report. It never puts the plain size in its place. The docs say to import again if your rules use `toSet()` with `size()`.
