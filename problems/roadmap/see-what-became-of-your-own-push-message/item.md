# See what became of your own push message

The sample rules let people send push messages to their own devices. But whoever sends one can't find out whether it arrived: the receipts are refused with 403, and `flyerbase messages send -wait` ends with that error after the message is out. Rules can't say "your own message" today, since they are asked about a message's id only.

A message now has an optional `sender` in the rules, the user who sent it: `resource is Message && resource has sender && resource.sender == principal`. With this line in the rules, people see how far their own messages are and what each device got, and nobody else's.

`sender` is there only if a signed-in user sent the message. For one that a service or a guest sent, an id that no message has, and a message whose receipts have begun to age out, there is none, and the rules decide as they do today. An answer never says whose message it is, and a refusal doesn't tell whether there is one with that id.

Nothing changes on its own: rules that let a service read all receipts still do, and rules whose schema doesn't know `sender` work as before and still refuse people.

The sample rules in the docs and in the flyer example have the line, so with them `-wait` works for a message to yourself. Messages that were sent before this change count too, as long as it is known how far they are.
