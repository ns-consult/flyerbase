# Put devices in topics from Go

A push message can go to a topic, but a Go program can't yet say which devices belong to one. It has to write those requests itself.

`db.RegisterDevice(ctx, "fcm", token)` makes a device known and gives its id. Doing it again with the same token gives the same id. `db.Subscribe(ctx, "match-12", device)` puts it in a topic, `db.Unsubscribe(ctx, "match-12", device)` takes it out, and `db.UnregisterDevice(ctx, device)` forgets it, so that no message reaches it any more.

Doing one of these twice isn't an error if the Messaging API takes it so. An empty provider, token, topic or device is an error before anything is sent, and so is a topic with a name that the API doesn't take. What the rules or the API refuse arrives as the SDK's usual errors, so that a program can tell "not allowed" from "not there".

A device's token is never part of an error, since whoever has it can send to that device.
