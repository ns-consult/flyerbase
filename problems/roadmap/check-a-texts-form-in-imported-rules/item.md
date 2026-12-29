# Check a text's form in imported rules

Many forms check an e-mail address in the rules: `request.resource.data.email.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$')`. `flyerbase rules import` drops such a rule, so nobody can send the form. It names it in the report, and there is no way to write the check in Cedar either.

`matches()` now works with every pattern that Firestore takes: with character classes, `{2,4}`, `(open|closed)`, `\\d` and `(?s)`. That goes for a field of the new document, the stored one or one that `get()` reads, at any depth, for a part of the path, a claim and `request.auth.uid`. `trim()` works on the same texts, as in `name.trim().size() > 0`.

The whole text has to match, as in Firestore, and `!` turns the answer round. A value that is missing or isn't a text makes the rule say no, with `!` too.

A pattern that Firestore refuses, or one that is put together from a field or a claim, is reported with its line, and its rule isn't counted as translated.

A list query whose rule needs such an answer from the stored document is refused, since a query can't ask it, and the docs say so. Patterns that are translated today keep their answers.
