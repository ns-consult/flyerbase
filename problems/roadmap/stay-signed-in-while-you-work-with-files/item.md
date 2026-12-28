# Stay signed in while you work with files

The `flyerbase data` commands can get their token themselves, with `-refresh-token-file` and `-auth-url`. `flyerbase storage list`, `get`, `put` and `delete` can't, so after a quarter of an hour they fail until you bring a new token.

They now take the same two flags and `$FLYERBASE_AUTH_URL`, with the same meaning. The command gets a token when it starts, and if the listing of a very large folder outlasts it, it gets the next one and goes on without showing anything twice or leaving anything out.

A new refresh token is in the file before the command goes on. The refresh token goes to the Auth API and nowhere else, never to the Storage API or the store, and no token is ever printed. If the Auth API says no, the command says so and ends with an error, and nothing was uploaded, saved or deleted.

`-refresh-token-file` and `-token-file` together are refused, and `import` takes neither. `-token-file` and `$FLYERBASE_TOKEN` work as they do today.
