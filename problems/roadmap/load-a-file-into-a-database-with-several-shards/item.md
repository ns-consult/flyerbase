# Load a file into a database with several shards

`flyerbase data load` sends up to 500 documents in one request. A database with several shards refuses a request whose documents are on more than one of them, so there `load` stops at the first one.

`flyerbase data load posts.jsonl -shards 4` loads the file. The flag says how many shards the database has, as with `data history`, and without it it is one. Each request then has documents of one shard only, as many as fit, so a large file takes about as many requests as today and not one for each document.

The outcome is the same as with one shard. If a document is in the file twice, the later line counts, or the first one with `-only-new`. The last line says how many were written and how many skipped. `load` reads the file as it goes and never needs all of it in memory, also when almost every document is on the same shard.

If something goes wrong, the error still says `go on with -from-line N`, and every document before line N is through. Some of the lines after it may be written already, since the shards don't move on at the same speed, and the error says so if it is the case. Loading them again does no harm.

If the number is wrong, the API refuses the request as it does today, nothing of that request is written, and the error says that `-shards` has to be the database's number. A number that no database can have is refused before anything is sent: it has to be a power of two from 1 to 1024. `-shards` with `-dry-run` is fine and changes nothing.
