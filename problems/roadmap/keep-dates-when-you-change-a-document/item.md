# Keep dates and other types when you change a document

A document can hold values that plain JSON doesn't have, such as a point in time, bytes or a place on the map. Today `flyerbase data set` turns them into plain text, also when they come straight from `flyerbase data get`.

`flyerbase data get posts/p1 -json` prints a document with its types. `flyerbase data set posts/p1 -document p1.json` writes such a file back, to the same document or another one, and every value keeps its type. One can change the file in between. Its version and times aren't written, and only `-if-version` makes the write depend on a version.

`set` and `update` can also be told the type of single fields with `-type`, as in `-type 'startsAt=timestamp'`, once or several times.

A type that doesn't exist, a type for a field that isn't there, and a value that doesn't fit its type are errors, and nothing changes. A file that isn't such a document is refused before anything is sent. Without the new flags, both commands do what they do today.
