# Save a whole folder of files

`flyerbase storage get uploads flyers/ ./flyers -recursive` saves all files of a folder in a bucket on this computer, with the folders in it, however many there are. It prints a line for each file, and at the end how many files and bytes it saved.

A file that is here already with the same size and content is skipped, so the command can be run again after it broke off. One with other content is left alone and named, unless `-overwrite` is given. Each file takes its name only once it is whole.

A name that would lead out of the folder on this computer, or that can't be a file here, is never written. It is named, and so is a file that is gone or refused when its turn comes, and one that would need a folder's name. The other files are still saved, and the command ends with an error if any wasn't. Files that you may not read aren't in the bucket's list, so the command doesn't know of them.

An empty or missing folder says that nothing is there. Without `-recursive`, `get` works as it does today.
