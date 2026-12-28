# Check a file of flags before you publish it

`flyerbase config publish` refuses a flag whose default isn't one of its variants. It doesn't look at the targeting, so a typo there goes live, and those whom it is meant for get an error instead of a value.

`flyerbase config check flags.json` looks a file over on this computer, without a server, and prints a line for each mistake, with the flag's name: all that `publish` would refuse, not only the first of it, and also outcomes of the targeting that aren't variants. For those it says the text and which variants there are.

It looks into the branches of `if`, also of one within another, and into the shares of `fractional`. `true` and `false` count as the variants of these names, as they do when the flag is served, and `null` stands for the default. Shared rules in `$evaluators` are followed, and one that isn't there is a mistake.

Only what is certainly an outcome is looked at. Texts that are compared with something, such as a country or a role, are never taken for variants. If an outcome is worked out, for example with `var` or `cat`, the command says that it can't tell, and that is no mistake.

It ends with an error if there is a mistake, and else says how many flags are fine. `-` reads the standard input, and `-json` prints the same for a program. `publish` stays as it is.
