# Delete a whole collection from your server

The Admin SDK's `db.recursiveDelete(db.collection('sessions'))` deletes a collection and everything below it. On Flyerbase's Firestore endpoint it waits some seconds, fails with "0 deletes failed" and deletes nothing. To find the end of the collection the SDK asks for names up to one with a NUL character, and the endpoint refuses that query.

A query by document name can now have a NUL character in the name that it is bounded by, in a filter and in a cursor. And a query can ask for everything below a path, whatever the collections there are called, which the SDK does too. Both give the documents that Firestore gives, in the same order.

So `recursiveDelete` works for a collection and for a document with collections below it, also where a document in between doesn't exist. Collections whose names only begin the same, such as `sessions2`, stay. Whoever may not list or delete these documents still can't.

A NUL character in a document's fields, in its name when it is written, or in a filter on a field is refused as today.
