# Send a push message from Go

A Go program can send a push message with the Go SDK, to one person, to everyone who follows a topic, or to one device. It gives a title and a text, and can add data, a priority and how long the message is worth delivering. The program gets the message's id back, and can ask with it which devices got the message and which didn't, and why.

If the rules don't allow the send, or the message is too large, the program gets the same kind of error as from the SDK's other calls. A message that names no target, or more than one, is refused before anything is sent. The Go SDK's page in the docs has an example.

Registering devices and subscribing them to topics isn't part of this item.
