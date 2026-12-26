# Look at your data from the terminal

`flyerbase data get posts/p1` prints a document, and `flyerbase data list posts` prints the documents of a collection, one per line. `list` can filter, sort and limit, for example `-where 'published == true' -order-by title -limit 10`. Both can print JSON for another program to read.

The commands ask the Data API with the token that you give them, from a file or the environment, so you see exactly what the rules let you see. If a document doesn't exist, or you may not read it, the command says which of the two the API answered and exits with an error. The token is never printed.

The commands only read. Changing data from the terminal isn't part of this item.
