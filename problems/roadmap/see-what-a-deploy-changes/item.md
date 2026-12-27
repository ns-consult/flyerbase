# See what a deploy would change

`flyerbase hosting deploy www ./dist -dry-run` says what a deploy would change on the site, and changes nothing. It lists the files that are new, the ones that are different and the ones that would be gone, compared with what the channel serves now, and how many stay the same. It also says if the redirects, rewrites or headers would change. With `-json` it prints the same for a program to read.

It works for previews with `-channel` too. For a channel that serves nothing yet, every file is new. If nothing would change, it says so.

Whatever a deploy refuses, such as a `firebase.json` with a mistake in it, the dry run refuses with the same message. Nothing is uploaded, and the channel's history stays as it was.
