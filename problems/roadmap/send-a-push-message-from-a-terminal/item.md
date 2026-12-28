# Send a push message from a terminal

`flyerbase messages send -to-user alice -title "Hello" -body "It works"` sends a push message through the Messaging API, and prints its id. It is the quickest way to see whether push works at all. `-to-topic` and `-to-device` send it to a topic or a device. Exactly one of the three is needed, and a title, a body or both.

With `-wait` the command stays until the message is finished, and says for how many devices it was, how many got it, and for the others why not. It ends with an error if a device didn't get it, or if it isn't finished after a minute, or after the time that `-timeout` gives. A message for nobody says so and isn't an error.

`flyerbase messages show ID` prints the same about a message that was sent before. An id that no message has is told apart from one that isn't finished. `-json` prints either for a program to read.

The address of the Messaging API and the sign-in work as with `flyerbase data`, with `$FLYERBASE_MESSAGING_URL`. The rules decide, and no token is ever printed.
