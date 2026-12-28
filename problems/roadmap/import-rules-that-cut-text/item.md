# Import rules that cut out part of a text

Firestore rules can take part of a text: `id[0:2] == 'aa'` asks what a document's id begins with. `flyerbase rules import` stops at the colon, so one such line hides everything else in the file.

The import now reads `x[1:3]`, `x[1:]`, `x[:3]` and `x[:]` wherever a rule can have a value, also inside a path such as `$(id[0:2])`. What isn't a range, such as `id[0:2:1]`, is still an error with its line.

It translates a range with whole numbers in it that is compared with a text by `==` or `!=`, for a part of the path, a field of the document and a claim of whoever asks. The answers are Firestore's. If the text is shorter than the end of the range, the comparison fails, so the answer is no for `==`, for `!=`, and with a `!` in front. The same goes for a field that isn't there or isn't a text. A start at or behind the end of the text fails too, and so does an end before the start. Characters count as Firestore counts them, where most emoji are two.

Any other use, such as a range of a list or one with a computed end, is reported with its line as not translated. Its expression counts as false, and all other rules in the file are still imported. `-min-coverage 100` refuses such a file. `id[0]` and all that is imported today stays as it is.

This is from [#1031](https://github.com/ns-consult/flyerbase/issues/1031).
