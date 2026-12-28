# Import rules with a value that may be missing

Many rules files have a helper like `function team() { return request.auth != null ? request.auth.token.team : null; }` and compare a field with it. Firestore takes that. `flyerbase rules import` says that a conditional must be a yes or no, and drops the rule.

The import now translates `condition ? value : null` and `condition ? null : value` where the result is compared by `==` or `!=` with a field, a claim, a text or `null`, written in place or in a function. The value can be a field or a claim.

Take the helper above, in a rule that also asks that the field `team` is a string. The right team may create the document. Another team may not, and neither may somebody who isn't signed in, or whose claim is missing, null or not a text. Only the side that the condition picks counts: the other one may be something that would fail, as `request.auth.token` does for a guest. If the picked side fails, for example because the claim is missing, the answer is no, for `!=` as well.

A field that is missing isn't the same as one that is null. Firestore says no to the first and lets the second equal a null helper. The import does the same, or reports the rule as not translated. It never says yes where Firestore says no, and a rule counts as fully translated only if the answers are the same. The rules that come out still load with all checks on. Other conditionals that aren't a yes or no are reported as today, with their line.

This is from [#1034](https://github.com/ns-consult/flyerbase/issues/1034).
