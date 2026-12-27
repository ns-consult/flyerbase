# See what a flag change does before you publish it

`flyerbase config publish web flags.json -dry-run` compares the file with what is published now and prints the difference: which flags are new, which are gone, and which changed. For each changed flag it names what changed, with the old and the new value: whether it is on, its values, its default, its metadata, and its targeting. Targeting is shown as it is written, before and after, not explained.

If a shared condition changed, it names that condition and every flag that uses it, also through another shared condition. A change to the set's own metadata is shown too.

It names the revision that it compared with, and it publishes nothing. A file that differs only in its layout, the order of its keys or how a number is written (1 or 1.0) is reported as no change. If nothing has been published yet, every flag is new. The command succeeds whether there are differences or not. A file that `publish` would refuse is refused in the same words, with an error.
