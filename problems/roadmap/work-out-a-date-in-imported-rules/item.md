# Work out a date in imported rules

A rule can open something for a number of days: `request.time < timestamp.date(2027, 3, 1) + duration.value(8, 'd')`. That is translated today. But if the date comes from a document, such as `int(day.split('-')[0])` for the year of `2027-03-01`, the import drops that part.

`timestamp.date()` now takes numbers that are worked out from a text of a document with `split()` and `int()`, and `duration.value()` can be added to it or taken off. The document can be the new one, the stored one or one that `get()` reads.

A text that has no such part, a part that isn't a whole number and a day that doesn't exist make the rule say no, as in Firestore.

A list query whose rule needs that from the stored document is refused, and the report of the import says so.
