# Save a large folder without signing in again

`flyerbase storage get uploads flyers/ ./flyers -recursive -refresh-token-file FILE` gets a new token while it lists the folder, but not while it saves the files. If that takes longer than a token is good for, usually fifteen minutes, every file after that is `not saved`.

The command now gets the next token whenever the last one has run out or the Storage API answers 401, and goes on. No file is left out, saved twice or listed as not saved because of it. That goes for eight files at the same time too: they ask the Auth API once and not eight times, since a refresh token may be good for one use only.

The same file is asked for once more after a 401, not again and again. If the new token is refused as well, that file is `not saved` with the reason.

If the Auth API refuses the refresh token, the command stops and says so, with how many files are through. Run it again after a new sign-in, and it skips what is there already. If the Auth API can't be reached, it says that.

The rest stays as it is: a new refresh token is in the file before the command goes on, it goes to the Auth API and nowhere else, no token is printed, also not in a file's line, and a signed link still goes to the store without a token. With `-token-file` or `$FLYERBASE_TOKEN` there is no next token, as today.
