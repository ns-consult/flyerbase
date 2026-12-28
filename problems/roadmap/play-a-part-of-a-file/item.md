# Send a part of a file, so that videos can be skipped through

A browser that plays a video asks for a part of the file at a time. The hosting server always sends the whole file, so on some devices a video doesn't play at all, and nobody can skip ahead. A download that broke off starts from the beginning.

The server now answers a request for one range, such as `Range: bytes=1000-1999`, `bytes=1000-` or `bytes=-500`, with 206, that part, and `Content-Range`. It says `Accept-Ranges: bytes` with every file. A range that ends behind the file ends with it, and one that begins behind it is 416 with the file's length.

`If-Range` with the file's `ETag` gives the part only if the file is still the same, and else the whole one. A range that can't be read, several ranges at once, and a range in another unit get the whole file, as today. So do a page for 404 and a request that isn't `GET`.

A part is always one of the file as it was deployed, never of a compressed form. Redirects, rewrites, headers and 304 work as they do today, answers of functions pass through unchanged, and `flyerbase hosting serve` does the same.
