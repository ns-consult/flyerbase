# Count documents and add them up from Go

The Data API can count the documents of a query, and add up a field or take its average, without sending the documents. The Go SDK can't ask for that yet, so a program has to read them all.

`db.Collection("cities").Where(...).Aggregate(ctx, flyerbase.Count("n"), flyerbase.Sum("people", "pop"), flyerbase.Average("mean", "pop"))` gives the numbers under the names `n`, `people` and `mean`, and the version of the data they were read at. The filters, the order, the limit and the cursors of the query count, and collection groups work too. Beside a sum or an average, a count counts only the documents that have the field, as the API does.

A count is a whole number. A sum of whole numbers keeps all its digits, also a very large one. An average of nothing is told apart from an average of 0. Results that aren't a number, or are infinite, arrive as Go has them.

None or more than five of these, a name that is used twice, and an empty name or field are errors before anything is sent. What the rules or the API refuse arrives as the SDK's usual errors.
