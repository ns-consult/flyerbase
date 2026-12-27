# Keep your site's trailing slashes

A `firebase.json` with `trailingSlash` in it can be deployed as it is. Today the deploy stops there.

With `"trailingSlash": false`, a visitor who opens `/about/` is sent to `/about`. With `true`, `/about` is sent to `/about/`, and the page shows there, whether it is `about.html` or `about/index.html`. What follows a `?` in the address is kept. Without the setting, everything stays as it is today.

The home page is never sent anywhere, nor is an address with no page behind it, nor a file such as `/logo.png`. The site's own redirects come first. An address that a rewrite answers is left alone. No address may send a visitor in a circle, or to another site.

`flyerbase hosting serve` does the same on this computer. Any value other than `true` or `false` is refused before anything is published.
