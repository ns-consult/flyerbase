# Compare whole lists and maps in imported rules

`request.resource.data.scope == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.scope` makes sure that a new document has its team's scope. With imported rules, that works for a text only. If the field is a list, a map, a number or a yes or no, Flyerbase refuses the write, although the import counts the rule as translated.

`==` and `!=` between two values of documents, claims or the rule itself now give Firestore's answer, whatever the values are:

- Two lists are equal if they have the same elements in the same order. `['a', 'b']` isn't `['b', 'a']`, and one element more makes a difference.
- Two maps are equal if they have the same keys with equal values, in any order.
- That goes on inside, for lists in maps and maps in lists.
- Values of two kinds are different: 5 isn't `'5'`, and `[]` isn't null. Null equals null.
- If one side is missing, both `==` and `!=` make the rule say no.

Each side can be a field at any depth of the new or the stored document, a field that `get()` reads, a claim, a parameter of a function, a list such as `['a', 'b']` or a map such as `{'level': 'private', 'members': []}`. An `is list` before the comparison changes nothing about it.

What still can't be compared is reported with its line, and isn't counted as translated. A list query whose rule needs such an answer from the stored document gives only documents that the rule allows, or is refused.

This is [#1189](https://github.com/ns-consult/flyerbase/issues/1189). It builds on `import-rules-with-an-empty-list`, which changes the same files.
