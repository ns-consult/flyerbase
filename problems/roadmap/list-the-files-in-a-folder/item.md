# List the files in a folder

The Storage API can tell you what is in a folder of a bucket, as Firebase Storage does: the files directly in it, with their size and content type, and the names of the folders in it. A folder with many files comes in pages, and going through all pages gives each file once.

You only see what the rules let you read. A file that you may not read is left out, and nothing in the answer gives away that it exists. If a folder holds only such files, its name isn't shown either.

The Storage API's page in the docs describes the call. The SDKs aren't part of this item.
