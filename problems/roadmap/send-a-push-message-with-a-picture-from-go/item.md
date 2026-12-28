# Pictures and replaced messages for push from Go

A Go program that sends a push message with the Go SDK can add a picture, by its web address. The devices show it as far as they can, as for messages sent without the SDK.

It can also give a message a name for its subject, such as `score-match-12`. If a newer message with the same name comes while an older one is still waiting for a device that is offline, the device gets only the newer one. That matters for scores and other news that replaces what came before.

A picture whose address isn't a full `https` address, and a name that is longer than 64 bytes, are refused before anything is sent. A picture alone, without a title or a text, is refused too. Messages without the two are sent exactly as today. The Go SDK's page in the docs has an example, and says what each kind of device does with them.
