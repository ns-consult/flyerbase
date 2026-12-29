# Import rules that have an empty list

`request.auth.uid in resource.data.get('members', [])` is how many rules read a list that may be missing. One such line stops the whole import: `flyerbase rules import` prints that the ruleset doesn't validate, and writes neither rules nor a report.

An empty list is now translated where a rule needs one, with Firestore's answers:

- as the default of `get()`: `x in m.get('members', [])`, `m.get('members', []).hasAny(['a'])` and `m.get('members', []).size() == 0`. A missing field is an empty list. One that is null or a text makes the rule say no.
- in `hasOnly([])`, which is yes only for an empty list, `hasAll([])`, which is yes for every list, and `hasAny([])`, which is always no. That goes for `keys()` and `affectedKeys()` as well.
- in `x in []`, which is always no.
- in `tags == []` and `tags != []`. A missing field makes both say no. Null, a text or a map isn't an empty list, so `!=` is yes.

No single rule stops an import any more. If the import can't write a rule that validates, that rule becomes false and is in the report with its line, and the other rules are written. `flyerbase rules check` accepts whatever the import wrote.

A list query whose rule needs such an answer from the stored document gives only documents that the rule allows, or is refused. Rules that are translated today keep their answers.

This is [#1180](https://github.com/ns-consult/flyerbase/issues/1180). It builds on `compare-a-server-timestamp-with-the-rules-time` and the items for imported rules before it, which change the same files.
