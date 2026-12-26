# Try a site on your own computer before you publish it

`flyerbase hosting serve ./dist -config firebase.json` serves the folder at an address on your own computer, just as the hosting server would after a deploy: the same clean URLs, redirects, rewrites, headers and 404 page. You need no cluster, no NATS and no storage for it. A mistake in the config is reported when it starts, in the words that a deploy would use. A changed file shows on the next reload.

A rewrite to a function has nothing to call there, so it answers with a page that names the function it would have called.
