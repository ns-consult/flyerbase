# Stay signed in while you work with your data

The token that `flyerbase data` uses runs out after a quarter of an hour. Then every command fails until you bring a new one.

With `-refresh-token-file FILE` and the address of the Auth API, the `data` commands get their token themselves, with the refresh token in the file. `flyerbase data watch` goes on for days that way: it gets a new token before the old one runs out, and shows no change twice because of it. The other commands get one when they start.

If the Auth API gives a new refresh token with the answer, the file has it afterwards, and a crash in between doesn't leave half a file. If it says no, for example because the person is blocked, the command says so and ends with an error. If it can't be reached for a moment, `watch` tries again as long as its token is still good.

The refresh token goes to the Auth API and nowhere else, not even when that address leads to another one. No token is ever printed. `-refresh-token-file` and `-token-file` together are refused. `-token-file` and `$FLYERBASE_TOKEN` work as they do today.
