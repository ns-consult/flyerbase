# Test changes to documents in your rules file

`flyerbase rules test` asks a whole file of questions, but a question can't say which fields an update changes, or what a new document has in it. So the rules that look at this can't be tested, and always count as missed.

A question can now end with the word `with`. After `update` the fields follow, written as for `flyerbase rules ask -fields`: `yes User::bob update Post::news with title,meta.rank`. After `create` the new document follows as JSON, as for `-document`: `no User::bob create Post::mine with {"owner": "alice"}`. The document needn't be in the data file. A comment can still follow.

The answer is the one that `flyerbase rules ask` gives with the same flags, and `-coverage` counts the policies that decided it. `with` after any other action, without anything behind it, or with something that isn't a list of fields or a JSON object is a line that isn't a question, which counts as failed.

Questions without `with` get the same answers as today.
