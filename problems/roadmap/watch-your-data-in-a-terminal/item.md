# Watch your data change in the terminal

`flyerbase data watch posts` prints the documents of a collection and then stays, with a line for each document that is added, changed or removed, as it happens. It takes the same filters, order and limit as `flyerbase data list`: a document that no longer fits them is shown as removed. `flyerbase data watch posts/p1` follows one document. Both can print one JSON object per line for another program to read.

You see only what the rules let you see. If the rules refuse, the command says so and exits with an error. If the connection drops, it connects again by itself, misses no document's latest state and doesn't print again what it has shown already. Ctrl-C ends it without an error.
