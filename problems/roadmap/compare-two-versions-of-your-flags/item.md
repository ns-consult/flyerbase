# Compare two versions of your flags

`flyerbase config diff web 3f9c2a1b7d04` shows how that earlier revision of your flags differs from the one that is published now, so you can see what a rollback to it would do before you do it. With two revisions, `flyerbase config diff web 3f9c2a1b7d04 8b1e44c0aa17` shows what changed from the first to the second.

It shows the difference in the same way as `flyerbase config publish -dry-run`: which flags are new, gone or changed, what changed in them, and which shared conditions, with the flags that use them. With `-json` it prints the same for a program to read.

If both are the same, it says so. The command succeeds whether there are differences or not. A flag set or a revision that doesn't exist, or is no longer kept, is an error that says which. Nothing is ever published by it.
