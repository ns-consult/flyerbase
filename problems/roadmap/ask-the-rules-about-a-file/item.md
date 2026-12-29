# Ask the rules about a file

`flyerbase rules ask` answers whether somebody may do something to a document. About a file it can answer only if the data file describes that file and every folder above it, written by hand in the form that the Storage API uses. A slip there gives an answer that isn't true.

The question can now have the file's path: `flyerbase rules ask -entities people.json -size 2048 -type image/png rules/ User::alice writeObject StorageObject::users/alice/a.png`. The command describes the file and its folders itself, exactly as the Storage API does, also with the owner that a folder such as `users/alice` gives. `-owner-folders` says which folders have owners, as in `flyerbase-storage`, and is `users` by default.

- `-size` is a number of bytes. A question about a file without `-size` or `-type` ends with an error if a policy for that action looks at what is missing, and says which flag to give.
- If the data file describes the file itself, it is taken from there, and `-size` and `-type` are an error, as for everything that isn't a file.
- A path that no upload could have, such as one with `..` or a `/` at its beginning, is an error.

In a file for `flyerbase rules test`, a question can end with the same after the word `with`: `yes User::alice writeObject StorageObject::users/alice/a.png with 2048 image/png`. A comment can still follow. A question about a file that says too little counts as failed, and its line says why. `-coverage` counts the policies that decided.

The answers are those that the Storage API gets. Questions that work today keep their answers. The docs have an example with an owner, somebody else and a guest.

This is part of [#1201](https://github.com/ns-consult/flyerbase/issues/1201).
