# Keep large whole numbers exact

A whole number above 9,007,199,254,740,992 comes back changed. Write `{"n": 9007199254740993}` with `PUT /v1/documents/a/b`, and a read gives `9007199254740992`, without any error. Ids from other systems are often that large, and Firestore keeps them.

Every whole number from -9223372036854775808 to 9223372036854775807 now stays as it was written, also inside maps and lists: with a create, a set, an update, a batch and a transaction, over the Data API and the endpoint for Firestore's SDKs. It is the same number in the document, in its event, in a query's answer and for somebody who listens.

An `increment`, `maximum` or `minimum` of whole numbers is exact too. A sum beyond those limits stops at the limit, as in Firestore. Where one of the two has a fraction, the result is what it is today.

Queries, listeners and rules tell such numbers apart: `where n == 9007199254740993` finds that document and not the one with 9007199254740992, and `<`, `>` and the order go by the exact value.

Everything else stays: `5.0` and `1e3` come back as 5 and 1000, a field of type `double` is rounded as a double is, and numbers beyond the limits or with a fraction are as today. What is stored already isn't changed. JavaScript itself rounds such a number when it reads it, so the web SDK stays as it is, and the docs say so.
