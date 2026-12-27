# Watch your data change in the terminal

`flyerbase data watch posts` prints the documents of a collection and then stays, with a line for each document that is added, changed or removed, as it happens. It takes the same filters, order and limit as `flyerbase data list`: a document that no longer fits them is shown as removed. `flyerbase data watch posts/p1` follows one document. Both can print one JSON object per line for another program to read.

You see only what the rules let you see. If the rules refuse, or it can't connect when it starts, the command says so at once and exits with an error. If the connection drops later, it connects again by itself, misses no document's latest state and doesn't print again what it has shown already.

A token runs out while you watch. If it came from a file, the command reads the file again and goes on with a newer token that is there. If there is none, it says that the token has run out and exits with an error. The token is never printed. Ctrl-C ends the command without an error.
