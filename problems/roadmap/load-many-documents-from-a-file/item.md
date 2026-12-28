# Load many documents from a file

`flyerbase data load posts.jsonl` writes the documents of a file, one per line, as `flyerbase data list posts -json` prints them. So a collection can be saved with one command and brought back, or into another environment, with the other. `-` reads the standard input. Dates and other types stay what they are, and a document's old version and times aren't written.

The documents are written many at a time, and the file is never read into memory as a whole. A document that is there already is replaced. With `-only-new` it stays as it is instead and is counted as skipped. At the end the command says how many it wrote and how many it skipped.

The rules decide as they do for an app. A line that isn't such a document is an error that names the line. If something goes wrong in the middle, the command says up to which line everything is written, and `-from-line` goes on after it.

`-dry-run` only reads the file through, finds the lines that aren't documents, and says how many documents there are in each collection.
