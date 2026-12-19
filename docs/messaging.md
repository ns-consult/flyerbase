# Messaging: push notifications

Flyerbase's counterpart of Firebase Cloud Messaging (issue #164). Flyerbase
keeps the device token registry, topics, fan-out and receipts. Delivery to
devices still goes through each platform's push service: FCM for Android,
APNs for Apple devices and Web Push for browsers. Code is in
[`internal/messaging`](../internal/messaging).

This is part 1: the registry, sends, the fan-out worker and receipts.
Provider adapters (part 2) and the `flyerbase-messaging` service with its
HTTP API, chart and end-to-end test (part 3) follow.

## Registry

A device registers its token with a provider (`fcm`, `apns` or `webpush`),
and with the signed-in user's uid if there is one. For Web Push the token
is the browser's push subscription JSON. A token's id is a hash of its
provider and value, so registering it again is a no-op, and registering it
for another user moves the device to that user.

Registrations and memberships live on the env's `FB_{P}_{E}_MESSAGING`
stream, one subject each, with the last message as the state:

| Subject | State |
| --- | --- |
| `fb.{p}.{e}.messaging.token.{id}` | the registration |
| `fb.{p}.{e}.messaging.user.{uid}.{id}` | the device belongs to the user |
| `fb.{p}.{e}.messaging.topic.{topic}.{id}` | the device is subscribed to the topic |

Unregistering or unsubscribing publishes a tombstone. Every change is a
`messaging.v1.*` event ([events](events.md)), so Functions can react to
them. Topic names use 1 to 128 letters, digits, `_` and `-`.

## Sends and receipts

A send is a `messaging.v1.sendRequested` event on `FB_{P}_{E}_MESSAGES` with
exactly one target, a token id, a topic or a user's uid:

```json
{"topic": "news",
 "notification": {"title": "Jazz night", "body": "Friday 8 pm"},
 "data": {"flyer": "events/abc"}, "priority": "high", "ttlSeconds": 3600}
```

Notification and data together are limited to 4 KiB, as in FCM.

Workers share one durable consumer of sends. For each send a worker
resolves the target's devices and delivers to each through the provider
adapter for its token, up to 16 at a time. It then publishes a receipt per
device on `fb.{p}.{e}.messages.receipt.{messageId}`:

- `messaging.v1.delivered`, with how many attempts it took;
- `messaging.v1.failed`, with the error.

Errors that may pass, such as a provider's 503, are retried three times with
backoff. A provider error marked permanent, such as a malformed message,
fails at once. When a provider says the token is no longer valid, the
worker unregisters it and the receipt has `unregistered: true`. Later sends
skip it.

The messages stream keeps sends and receipts for 7 days.
