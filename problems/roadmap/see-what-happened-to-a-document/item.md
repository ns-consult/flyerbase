# See what happened to a document

`flyerbase data history posts/123` lists a document's changes, oldest first: when each was made, by whom, whether the document was made, changed or deleted, and which fields are different after it. With `-version` and a version from that list, it prints the whole document as it was then, in a form that can be saved to a file. With `-json` it prints the list for a program to read.

It is a command for whoever runs the project: it reads the log itself, as `flyerbase repair` does, and doesn't ask the rules. It changes nothing.

The log keeps older changes only for a while. If a document's earlier changes are no longer there, the command says that the list begins later, instead of making it look as if the document was new. A deleted document's changes can still be listed. A document that was never there is an error.
