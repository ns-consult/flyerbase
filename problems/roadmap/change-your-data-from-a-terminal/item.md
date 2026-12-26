# Change your data from the terminal

Next to `flyerbase data get` and `list`, three commands change a document. `flyerbase data set posts/p1 '{"title": "Hello"}'` writes the whole document, and creates it if it isn't there. `flyerbase data update posts/p1 '{"likes": 3}'` changes only the fields you name and fails if the document doesn't exist. `flyerbase data delete posts/p1` deletes it. The content can also come from a file or standard input.

Each command goes through the Data API with your token, so the rules decide, and it prints the document's new version. With `-if-version 12`, a command changes nothing if the document has moved on since, and says which version it has now. Content that isn't a JSON object is refused before anything is sent. Everything that fails exits with an error, and the token is never printed.
