# Send your site compressed

The hosting server sends every file as it is, so a page with a lot of script or text takes several times longer to load than it has to. Firebase Hosting compresses such files.

A browser that says it takes `gzip` now gets text compressed: HTML, CSS, JavaScript, JSON, XML, SVG, WebAssembly, plain text and web app manifests, from 1,024 bytes on. Pictures, videos, fonts in `woff2` and other files go out as today, and so does a file that wouldn't get smaller. The page for 404 and a rewrite's file are compressed too.

Each file is compressed once and then kept in memory with the others, within the same limit. The compressed form has an `ETag` of its own, and a browser that has it still gets 304. Every answer that depends on it says `Vary: Accept-Encoding`. `Content-Length` is that of what is sent, also for `HEAD`.

A browser that doesn't ask for it, or refuses it with `gzip;q=0`, gets the file as today. If the site's own config sets `Content-Encoding`, nothing is compressed. Answers of functions pass through unchanged. `flyerbase hosting serve` does the same.
