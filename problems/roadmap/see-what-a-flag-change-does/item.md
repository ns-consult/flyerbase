# See what a flag change does before you publish it

`flyerbase config publish web flags.json -dry-run` compares the file with what is published now and prints the difference in words: which flags are new, which are gone, and for each changed one what changed, from what to what. That covers whether the flag is on, its values, its default and who gets which. If a shared condition changed, it names the flags that use it.

It names the revision that it compared with, and it publishes nothing. A file that differs only in its layout or the order of its keys is reported as no change. If nothing has been published yet, every flag is new. A file that `publish` would refuse is refused in the same words.
