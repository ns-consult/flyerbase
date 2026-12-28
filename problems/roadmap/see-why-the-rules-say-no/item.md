# See why the rules say no, while it happens

When an app gets "not allowed", the rules know which policy decided. They say so in the decision log, but there is no command to look at it, so finding the reason means guessing.

`flyerbase rules watch -env prod` prints each decision from now on, one per line: the time, `yes` or `no`, who asked, the action, on what, and the names of the policies that decided. Then you do in the app what fails, and see why. A refusal without any policy says that no policy allows it, and an error in a policy is shown.

`-no` shows only what is refused, `-who User::bob` only what bob asks, `-action update` and `-on Post::news` only those. All that are given have to fit. It goes on until Ctrl-C, or ends after as many lines as `-limit` says, or after the time in `-for 2m`. `-json` prints one object per line for a program, also with the version of the rules and what the request was asked with.

It listens over NATS, stores nothing, and slows nobody down. What happened before it began isn't shown, and it says so when it starts. If decisions come faster than it can print them, it says that some are missing. The log never holds a document's values, so it can't show them. Names can't change what the terminal shows.
