# Let people in whose claim has another form

A rule of your app asks `'orders:view' in request.auth.token.permissions`. Somebody's token has a number in that list, or a text in place of the list. With imported rules, Flyerbase then refuses everything that person asks for, also where the rule only wants them to be signed in. Firestore says no only where a rule reads the claim, and often not even there.

With imported rules, a claim of another form than the rules expect now touches only the expressions that read it. `request.auth.uid == userId || 'orders:view' in request.auth.token.permissions` lets the owner in, whatever the claim is. That goes for every claim, whether the rules expect a list, a text, a number or a yes or no, and also for one inside another claim.

What such an expression says is Firestore's answer:

- In a list with a text and other things, `in`, `hasAny`, `hasAll` and `hasOnly` see all of it: `'a' in ['a', 7]` is yes, and `['a', 7].hasOnly(['a'])` is no.
- `['a', 7].size() > 0` is yes.
- If the claim isn't a list, `in` and its opposite, `!('a' in claim)`, both make the rule say no.
- `claim == 'x'` is no for a number, and `claim != 'x'` is yes.

Nobody gets more than Firestore gives them. Where the answer can't be Firestore's, such as `in` with a claim that is a map, it is no, and the docs say so.

Documents, queries and listeners are decided the same way, and `flyerbase rules replay` shows it. Rules that weren't imported stay as they are. A rule that looks for texts and numbers in the same claim is still reported with its line, as today.

This is the first part of [#1178](https://github.com/ns-consult/flyerbase/issues/1178). It builds on `work-out-a-date-in-imported-rules` and the items for imported rules before it, which change the same files.
