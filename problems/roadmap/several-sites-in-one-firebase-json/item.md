# Several sites in one firebase.json

A Firebase project can have several sites, with a list of them in its `firebase.json`. Today a deploy stops there.

`flyerbase hosting deploy shop ./dist -config firebase.json` takes the entry for `shop` from the list, by its `site` or its `target`, with its redirects, rewrites, headers and files to ignore. The others play no part. `flyerbase hosting serve` takes the name of the site with a flag, `-site shop`, and does the same on this computer.

If no entry has the name, the command says which names there are. If two have it, or `serve` gets a list with more than one site and no name, it says so. A mistake in the entry that is used is refused as today, and one in another entry isn't. In each of these cases nothing is published.

A `firebase.json` with a single site works as it does today, whatever its name.
