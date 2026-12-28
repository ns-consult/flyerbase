# See whom new rules affect

`flyerbase rules compare -entities data.json old/ new/` shows what becomes different when one ruleset takes the place of another. It asks both whether each person in the data file may do each action with each document in it, and prints a line for every answer that differs: `now yes: User::bob get Post::news` or `now no: User::carol delete Post::shared`, with the policy that decides it in the new rules.

At the end it says how many of how many answers differ. If none does, it says that. The command succeeds either way. With `-fail-on-yes` it ends with an error if anybody may do something new, so that a build stops before rules get too wide.

An action that only one of the two rulesets has is named, and so is a question that only one of them can answer, for example because the schema changed. A question that neither can answer, such as an update whose fields decide, is counted and said at the end, so that nobody takes it for unchanged.

It needs no server and changes nothing. With `-json` it prints the same for a program to read.
