# Test your rules from a file

`flyerbase rules test` takes a ruleset, the data file that `flyerbase rules ask` uses, and a file of questions with the answers that you expect: Bob may read this post, Carol may not. It asks them all and says how many came out as expected. No server is needed, so it can run before every deploy.

For each answer that is different, it shows the question, its line in the file, what was expected, what came out and which policies decided it. It then ends with an error, so that a build stops there. The questions after it are still asked.

A question that can't be answered, for example because it names a person or an action that nobody knows, counts as failed, also where the expected answer is no. A file without any questions is an error too. Empty lines and comments are fine, and the docs show an example file.
