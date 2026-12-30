# Keep wrong answers out of a CDN

Many sites give their scripts names such as `/assets/app.3f2a.js` and let caches keep them for a year, with a `Cache-Control` for `**/*.js` in `firebase.json`. After a release the old script is gone. A browser with the old page asks for it, gets the page for 404 or, through a rewrite of `**`, `index.html`, and that wrong answer carries the year too. A CDN in front then hands it to everybody, also after a rollback has brought the script back. And what a function answers to one person has no word about caches at all, so it is up to the CDN whether the next person gets it.

- Every 404 of a site is `Cache-Control: no-cache`, with the site's own page and without one, whatever the config says.
- If a rewrite answers with an HTML file at an address whose last part ends like another kind of file (`.js`, `.css`, `.png`, but not `.html`), that is `no-cache` too. At an address without such an end, such as `/orders/17`, the config still decides.
- In both cases `Expires`, `CDN-Cache-Control` and `Surrogate-Control` from the config are left out. Its other headers stay.
- A function's answer without a `Cache-Control` gets `private`, as on Firebase. One that says how it may be kept goes out as it is.
- A function's answer that sets a cookie is always `private, no-cache`, without `Expires`, `CDN-Cache-Control` and `Surrogate-Control`.
- If the function can't be reached, or the host has no site or release, the error is `no-store`.

Files that are there, their headers, status codes and bodies stay as they are. Trying a site locally with `flyerbase hosting serve` treats files the same way. The hosting guide gets a section on putting a CDN in front: which answers it may keep, and that it has to keep each host, path and query apart.

This is part of [#1334](https://github.com/ns-consult/flyerbase/issues/1334).
