# Tell a time from a text in imported rules

In Firestore's rules a timestamp, bytes, a reference and a text are values of different kinds. Flyerbase stores each of them in JSON and remembers its kind beside the document ([ADR-0016](../../../docs/adr/0016-firestore-value-types.md)). Imported rules now go by that kind wherever they look at a value, with Firestore's answers:

- `at is string` is no for a timestamp, bytes and a reference, and `at is timestamp`, `raw is bytes` and `ref is path` are yes for them. `!(at is string)` is yes for a timestamp.
- `at == '2026-07-01T00:00:00Z'` is no for a timestamp, whatever its time, and `!=` is yes. The same goes for `at in ['2026-07-01T00:00:00Z']`, for `hasAny`, `hasAll` and `hasOnly`, and for two fields of different kinds.
- What only a text has, such as `matches()`, `split()`, `lower()` and `trim()`, `+` with a text, or `>` against a text, makes the rule say no for the other kinds, also with `!` before it.
- `size()` of bytes counts the bytes, and a timestamp or a reference has none.

That holds for the stored document, the new one, one that `get()`, `getAfter()` or `exists()` reads, at any depth and inside lists. A claim is never a timestamp.

A document that was written over the Data API without kinds has only texts. Where a rule needs a time there, a text that is one in the usual form still counts as one, as today, so `resource.data.at < request.time` keeps working. Where a rule needs a text, it is a text.

A list query under such a rule gives only documents that the rule allows, or is refused. Rules that are translated today keep their answers for texts, numbers, lists and maps, and rules that were imported earlier go on as they are until they are imported again.

This builds on `compare-whole-lists-and-maps-in-imported-rules` and `check-what-is-inside-a-map-in-imported-rules`, and changes the same files as `find-names-and-numbers-in-one-claim`.
