# Import rules for ids that are made of fields

Some apps build a document's id from its content, such as `alice-news` for the user `alice` and the code `news`. Their rules check it: `id == request.auth.uid + '-' + request.resource.data.code`. `flyerbase rules import` drops such a rule, since Cedar can't join texts. Without the check anybody could take any id.

The import now translates a part of the path that is compared by `==` or `!=`, on either side, with up to eight parts joined by `+`. A part is a text, `request.auth.uid`, a claim, a part of the path, or a field of the new document. The Data API works out the joined text itself for each request, so a client can't send it.

The answers are Firestore's. The joined text must be exactly the id, also with accents or emoji, and also if a field has the `-` in it. A field that is missing, null, a number or anything else but a text makes the comparison fail, so the answer is no, for `!=` too. An empty text is a text.

On an update the check looks at the document as it will be. Changing another field is fine, and changing `code` alone is refused, because the id no longer fits.

Every other way of joining is reported as not translated, with its line, and counts as false. Rulesets that were imported before work as they did.

This is from [#1036](https://github.com/ns-consult/flyerbase/issues/1036).
