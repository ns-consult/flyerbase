# Ask your rules who may do what

`flyerbase rules ask` tells you, without a running server, whether a ruleset lets someone do something. For example: may bob read the post `shared`? It takes the ruleset's directory, who asks, what they want to do and to what, and a file with the people and documents that the rules look at, in the format that `flyerbase-rules diff` reads already.

The answer is yes or no in words, with the names of the policies that decided it. If no policy allows it, it says that. It is the answer that the rules engine would give for the same ruleset and the same data. A person, a document or an action that the ruleset or the file doesn't know is an error that names it, not a no.
