# List a folder's files from Go

A Go program can list what is in a folder of a bucket with the Go SDK: the files with their name, size and type, and the folders in it. It can go through all of a folder without handling pages itself, or ask for one page at a time and go on later from where it stopped.

The program sees what its user may read, as with the Storage API. A page that comes back short or empty before the end isn't taken for the end. An empty folder, and one that isn't there, give an empty list and no error.

If a page can't be read, the program gets an error of the same kind as from the SDK's other calls, and never a shortened list that looks complete. The Go SDK's page in the docs has an example.
