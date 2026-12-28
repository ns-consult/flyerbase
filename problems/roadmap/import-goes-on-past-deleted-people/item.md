# Import people without stopping at somebody you deleted

If somebody was deleted here and is still in the export from Firebase, `flyerbase users import` stops at them with an error, and nobody after them comes in. `-dry-run` doesn't warn: it says that they would be created.

The import now leaves people alone who were deleted here, and goes on with the rest. Deleting somebody erases their personal data for good, so an old export never brings them back, and there is no flag for it.

It says how many it left out and names them by their ids, also with `-dry-run`, and with `-json` in a list `deleted`, which is empty if there are none. They don't count as created or as conflicts, and the command succeeds if nothing else is wrong.

If somebody signs in or is changed at the very moment of the import, it reads them again and goes on instead of stopping. If they are deleted at that moment, they stay deleted. Everything else about the import stays the same, with and without `-keep-access`.
