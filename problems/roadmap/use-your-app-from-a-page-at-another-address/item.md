# Use your data and files from a page at another address

The web SDK works only if your page and Flyerbase have the same address in the browser. From `https://app.example.com`, a browser doesn't let a page call `https://api.example.com` unless that server agrees, and neither the Data API, nor the realtime service, nor the Storage API ever does. Only the Auth API can, with `-cors-origins`.

`flyerbase-data`, `flyerbase-realtime` and `flyerbase-storage` now take the same flag: `-cors-origins=https://app.example.com,http://localhost:5173`. A page at one of these addresses can do all that the web SDK does with that service: read, write and listen to documents, and upload, list, link and delete files. It can read the answers, refusals and errors too, and the headers `ETag` and `Retry-After`.

The browser's question before a request (`OPTIONS`) is answered without a token, with the methods and headers that the service takes, and never reaches the rules or the store. All other requests need their token and pass the rules as they do today.

An address has to match exactly, with its scheme and port. `https://app.example.com.evil.example`, `null` and any other address get no such headers, and `*` or something that isn't an address keeps the service from starting, with an error that names it. Cookies are never allowed, and `Vary: Origin` keeps a cache from mixing up answers.

Without the flag, everything is as today, and WebSockets keep their own `-ws-origins`. A file that a page reads with `fetch` from its signed link comes from the store, which has its own setting for this. The docs say so.
