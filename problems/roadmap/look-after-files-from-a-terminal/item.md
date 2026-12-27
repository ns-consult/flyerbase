# Look after your files from a terminal

`flyerbase storage list uploads flyers` shows what is in a folder of a bucket: its folders, and its files with size and type, however many there are. `storage get uploads flyers/jazz.png` saves a file on this computer, `storage put uploads flyers/jazz.png ./jazz.png` uploads one, and `storage delete uploads flyers/jazz.png` deletes one. They go through the Storage API, which is named and signed in to the way `flyerbase data` does it with the Data API, so the rules decide as they do for an app.

`get` doesn't write over a file that is already on this computer unless it is told to. If a download breaks off, no half file is left under the name. `put` works out the type from the file's name, and a flag can set it.

Where the rules say no, a file isn't there, or a file is too large, the command says which of these it is and ends with an error. `delete` takes one file, never a folder.

`flyerbase storage import` stays as it is.
