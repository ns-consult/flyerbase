# Give a missing value a default in imported rules

Rules read what may be missing with `get()` and a default: `request.auth.token.get('tenantId', null) != null`, or `resource.data.get('options', {}).get('mode', '') == 'dark'`. `flyerbase rules import` takes a text, a number or a list as the default. With `null`, with `{}` and with a list of names as the key it drops the rule.

- **`null` as the default** works with `==`, `!=`, `is` and `in`. `get('tenantId', null) == null` is true if the claim is missing and also if it is there as `null`. `is string` is false for both.
- **`{}` as the default** works if another `get()` follows. If `options` is missing, that one gives its own default. If `options` is there and isn't a map, the rule says no.
- **A list of names as the key**, `get(['profile', 'plan'], 'free')`, goes down one name at a time. The default counts if one of them is missing, and also if something on the way isn't a map.

All three work for claims, for the document as it is and as it would be, and for a document that `get()` reads. Two of them can be compared with each other: `resource.data.get('org', null) == request.resource.data.get('org', null)` is true if both are missing.

A map with something in it as the default, and a name that is only known when the request comes, are dropped and reported as today.

This is part of [#1179](https://github.com/ns-consult/flyerbase/issues/1179). It builds on `look-up-the-document-that-a-claim-names`, which changes the same files.
