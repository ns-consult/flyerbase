# Open a page when somebody taps a push message

Somebody who taps a push message wants to see what it is about. Today a message can only hide the address in its data, and each app has to find it there.

A message's `notification` now takes a `link`, a full `https` address: `{"uid": "alice", "notification": {"title": "Jazz night", "link": "https://example.com/events/abc"}}`. In a browser it is the address that FCM opens when the message is tapped. A browser with Web Push and an app on iOS or Android get it with the message under the name `link`, and the docs show the few lines that open it.

A `link` needs a title or a text beside it. An address that isn't `https`, has no host, or is longer than 2,048 bytes is refused with 400, and so is a message that has its own `link` in its data beside it. It counts for the limit of 4 KiB.

The Go SDK's `Message` gets a field `Link`, which is checked in the same way before anything is sent. A message without a link reaches every device byte for byte as it does today, and one that was sent before an update still goes out.
