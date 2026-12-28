# Messaging: push notifications

Flyerbase's counterpart of Firebase Cloud Messaging (issue #164). Flyerbase
keeps the device token registry, topics, fan-out and receipts. Delivery to
devices still goes through each platform's push service: FCM for Android,
APNs for Apple devices and Web Push for browsers. Code is in
[`internal/messaging`](../internal/messaging).

In place: the registry, sends, the fan-out worker, receipts, adapters for
Web Push, FCM and APNs, and the `flyerbase-messaging` service with its HTTP
API. The chart, edge route and end-to-end test follow.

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

A notification can also [open a page on a tap](#open-a-page-on-a-tap).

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

Whether a message is finished is on `fb.{p}.{e}.messages.progress.{messageId}`,
as `messaging.v1.progressed` events, of which the last one counts:

- `{"messageId", "finished": false}` when the message is sent, just before the
  send itself;
- `{"messageId", "finished": true, "devices": 2}` once a worker is through with
  every device and all receipts are stored. `devices` is how many devices have
  a receipt, 0 if there was nobody to send to. A device that is unregistered
  before its turn has no receipt and doesn't count.

A Function can listen to them to act when a message is done.

If a worker stops in the middle, another one goes on with the devices that have
no receipt yet. A server that is told to stop, for example in an update, tells
its workers at once. They take no other message and begin with no other device.
The push services get two seconds more to answer for the devices that the
workers are at. Then a worker hands back the message that it isn't through
with, and half a second later another one goes on with it. If there is no other
server, the next one goes on with it as soon as it runs. A server that is
killed can't hand anything back: its message waits for five minutes, until NATS
gives it to another worker.

The same happens when a receipt or the last event can't be stored, so a device
whose receipt was lost can get a message twice. So can one whose push service
hadn't answered yet when its worker stopped. After five tries a message is given
up, and stays unfinished: each worker that begins with it is one try. A finished
message goes to nobody else, whoever joins its topic later.

The messages stream keeps sends, receipts and progress for 7 days.

## Open a page on a tap

A notification can have a `link`:

```json
{"uid": "alice",
 "notification": {"title": "Jazz night", "body": "Friday 8 pm", "link": "https://example.com/events/abc"}}
```

It is a full `https` address of at most 2,048 bytes, without white space or
control characters. It counts for the limit of 4 KiB, needs a title or a body
beside it, and can't be used with a `link` in the message's `data`. Anything
else is refused with 400. Each device has the link in one place:

| Device | Where the link is | Who opens it |
| --- | --- | --- |
| Browser, through FCM | `webpush.fcm_options.link` | the browser |
| Browser, with Web Push | `notification.link` in the push event's JSON | your service worker |
| Android, through FCM | `link` in the message's data | your app |
| iOS, through APNs | `link` beside `aps` in the payload | your app |

A service worker for Web Push keeps the link with the notification and opens it
on a tap:

```js
self.addEventListener("push", (event) => {
  const { notification = {} } = event.data.json();
  event.waitUntil(self.registration.showNotification(notification.title ?? "", {
    body: notification.body,
    image: notification.image,
    data: { link: notification.link },
  }));
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const { link } = event.notification.data ?? {};
  if (link) event.waitUntil(self.clients.openWindow(link));
});
```

In an iOS app, the notification center's delegate opens it:

```swift
func userNotificationCenter(_ center: UNUserNotificationCenter,
                            didReceive response: UNNotificationResponse) async {
    let userInfo = response.notification.request.content.userInfo
    if let link = userInfo["link"] as? String, let url = URL(string: link) {
        await UIApplication.shared.open(url)
    }
}
```

On Android a tap starts your app's launcher activity, with the message's data as
extras of its intent. The activity also gets a message without a link:

```kotlin
override fun onCreate(savedInstanceState: Bundle?) {
    super.onCreate(savedInstanceState)
    openLink(intent)
}

override fun onNewIntent(intent: Intent) {
    super.onNewIntent(intent)
    openLink(intent)
}

private fun openLink(from: Intent) {
    val link = from.getStringExtra("link") ?: return
    from.removeExtra("link") // so that turning the phone doesn't open it again
    startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(link)))
}
```

While the Android app is open it shows no notification by itself: your
`FirebaseMessagingService` gets the message, with the link in
`message.data["link"]`.

## Web Push

The Web Push adapter needs nothing beyond Go's standard library. It encrypts
each payload for the browser per RFC 8291 (`aes128gcm`, RFC 8188), checked
against the RFC's own test vector, and signs each request with VAPID
(RFC 8292).

- **Keys.** The VAPID key is a P-256 key, in PEM (as
  `openssl ecparam -name prime256v1 -genkey -noout` prints it) or as its
  base64url private scalar, the form web push libraries print. Browsers subscribe with its
  public key as `applicationServerKey`.
- **Subscription.** The browser's `PushSubscription` JSON is the token. It
  is checked at registration and stored in one canonical form, so the same
  browser always has the same id.
- **Payload.** The service worker's push event gets JSON
  `{"messageId", "notification", "data"}`.
- **Request headers.** `TTL` comes from `ttlSeconds` (default 4 weeks) and
  `Urgency` from `priority`. `collapseKey` becomes the `Topic` header, so a
  newer message replaces one not yet delivered.
- **Responses.** 404 or 410 mean the browser unsubscribed, so the worker
  unregisters the token. 429 and 5xx are retried. Other 4xx fail at once.

## FCM

The FCM adapter calls the FCM HTTP v1 API for the Firebase project the app's
tokens belong to. It authenticates as a Google service account, from a key
file or from Application Default Credentials (Workload Identity on GKE),
with the `firebase.messaging` scope.

- **Fields.** The notification and data go as they are, with `messageId`
  added to the data. Priority, TTL and collapse key map to the `android`
  block.
- **Errors.** `UNREGISTERED` and `SENDER_ID_MISMATCH` unregister the token.
  `QUOTA_EXCEEDED`, `UNAVAILABLE`, `INTERNAL`, 429 and 5xx are retried.
  Anything else, such as `INVALID_ARGUMENT`, fails at once.

## APNs

The APNs adapter calls Apple's HTTP/2 API, `api.push.apple.com` or the
sandbox. It authenticates with the team's `.p8` key, its key id and the team
id. The signed provider token is reused for 50 minutes, because Apple
accepts one for an hour and throttles refreshing more often than every 20
minutes. After an `ExpiredProviderToken` answer it signs a new one and tries
once more.

- **Notifications.** A message with a notification is an `alert` push, at
  priority 10, or 5 for `priority: normal`. An image sets
  `mutable-content`, so a notification service extension can fetch it.
- **Data only.** A data-only message is a `background` push with
  `content-available`, which Apple requires at priority 5.
- **Payload.** Data keys and `messageId` sit beside `aps` in the payload,
  limited to 4 KiB. `ttlSeconds` becomes `apns-expiration` and `collapseKey`
  becomes `apns-collapse-id`.
- **Errors.** 410, `BadDeviceToken` and `DeviceTokenNotForTopic` unregister
  the token. 429 and 5xx are retried. Other errors fail at once.

## HTTP API

`flyerbase-messaging` serves the API and runs the delivery workers. Every
call is authorized by the rules engine with the Cedar actions below. A
ruleset that doesn't declare an action denies it, so messaging stays closed
until rules open it.

| Call | Action and resource |
| --- | --- |
| `POST /v1/messaging/devices` `{"provider", "token"}` | `registerDevice` on `Device::"{id}"` |
| `GET /v1/messaging/devices` | signed in: your own devices; with `?uid=`, `manageDevice` on each |
| `GET /v1/messaging/devices/{id}` | owner, or `manageDevice` |
| `DELETE /v1/messaging/devices/{id}` | owner, or `manageDevice` |
| `PUT /v1/messaging/topics/{topic}/devices/{id}` | owner or `manageDevice`, and `subscribe` on `Topic::"{topic}"` |
| `DELETE /v1/messaging/topics/{topic}/devices/{id}` | owner, or `manageDevice` |
| `POST /v1/messaging/messages` (a message) | `send` on `Topic::"{topic}"`, `Recipient::"{uid}"` or `Device::"{id}"` |
| `GET /v1/messaging/messages/{id}/receipts` | `readReceipts` on `Message::"{id}"` |
| `GET /v1/messaging/webpush/key` | none: the VAPID public key for `pushManager.subscribe` |

A device registered by a signed-in user belongs to that user. In rules,
`Device` has an optional `owner` (a `User`) and `Recipient` has `user`. A
device registered without a user is managed by whoever holds its id, which
only the registering client was told. Registering someone else's device
needs `manageDevice`. A send answers 202 with the message id.

`GET /v1/messaging/devices` lists your own devices, each with the topics it is
in now:

```json
{"devices": [
  {"id": "3f1c0a9be27d4586a1f0c2d3e4b5a697", "provider": "fcm", "topics": ["news", "offers"]},
  {"id": "b2d4f6081a3c5e7092b4d6f8a0c1e3f5", "provider": "apns", "topics": []}
]}
```

`?uid=bob` lists Bob's devices instead: those for which the rules allow you
`manageDevice`. The others are left out, so an empty list can also mean that
you may see none. Services and agents have no devices of their own and always
need `?uid=`. The push token is never in an answer.

The receipts of a message come with how far it is:

```json
{"receipts": [{"messageId": "01JFG0A1B2C3D4E5F6G7H8J9K4", "tokenId": "d1", "attempts": 1}],
 "finished": true, "devices": 1}
```

`finished` is `false` until the workers are through with every device. Once it
is `true`, all receipts are in the answer and `devices` says how many devices
have one. It is left out when nobody knows: for an id that no message has, for
a message that was sent before Flyerbase kept track, and once the receipts have
begun to age out.

Rules that let
users message their own devices and let services send anywhere:

```cedar
permit (principal, action == Action::"registerDevice", resource);

permit (principal is User, action == Action::"send", resource)
when {
  (resource is Recipient && resource.user == principal) ||
  (resource is Device && resource has owner && resource.owner == principal)
};

permit (
  principal is Workload,
  action in [Action::"send", Action::"readReceipts", Action::"manageDevice"],
  resource
);
```

Providers are configured with flags, and each is optional:

- **Web Push:** `-vapid-key-file`, `-vapid-subject`.
- **FCM:** `-fcm-project`, plus `-fcm-credentials-file`. Without the file it
  uses Application Default Credentials.
- **APNs:** `-apns-key-file`, `-apns-key-id`, `-apns-team-id`,
  `-apns-topic`, `-apns-sandbox`.

A device whose provider isn't configured gets a failed receipt.

Go programs send messages, read receipts and wait until a message is finished
with the [Go SDK](sdk-go.md#push-messages).

## From a terminal

`flyerbase messages` sends a push message and says which devices got it:

```sh
flyerbase messages send -to-user alice -title "Hello" -body "It works" -wait
```

```text
01JFG0A1B2C3D4E5F6G7H8J9K4
finished: 1 of 2 devices got it
0f8e3c1d2b4a59687786a5b4c3d2e1f0  the push service no longer knows the token
```

- `flyerbase messages send` needs exactly one of `-to-user UID`, `-to-topic TOPIC` and
  `-to-device ID`, and `-title`, `-body` or both. It prints the message's id.
- With `-wait` it stays until the message is finished and prints what became of it. For
  each device that didn't get it, there is a line with its id, a tab and the reason. It
  exits with 1 if there is one, and if the message isn't finished after a minute, or
  after the time in `-timeout`, such as `10s`.
- `flyerbase messages show ID` prints the same of a message that was sent before. An id that
  no message has is an error. It can also say `not finished`, or `unknown whether it is finished` if
  the API can't say it.
- `-json` prints one object instead, with `id`, `finished`, `devices`, `delivered` and
  `failed`. What isn't known is left out.

`send` never sends a message twice. If nobody can know whether it went out, for example because
the connection broke, the error says that it may have been sent.

`-url`, or `FLYERBASE_MESSAGING_URL`, is the API's address, `http://localhost:8080` by default. You
sign in as with [`flyerbase data`](data-api.md#from-a-terminal), and the rules decide as
they do for an app.

## Deploying

The env chart runs `flyerbase-messaging` when `messaging.enabled` is set
(it is off by default). Each provider is on when its values are set, and the
chart won't render without at least one:

```yaml
messaging:
  enabled: true
  webPush:
    secret: vapid        # key vapid-key: the VAPID private key
    subject: mailto:ops@example.com
  fcm:
    project: my-firebase-project
    secret: ""           # key credentials.json; empty = Workload Identity
  apns:
    secret: apns         # key key.p8
    keyID: ABC123DEFG
    teamID: DEF123GHIJ
    topic: com.example.app
```

The edge routes `/v1/messaging/...` on the env host to the service and
checks tokens there, as it does for the other APIs ([edge](edge.md)). The
rules need the messaging entity types and actions in the schema; the flyer
triage demo's ruleset (`examples/flyer-triage/rules`) has them, with
policies in `06-messaging.cedar`.

The e2e test (`hack/e2e.sh`) delivers to a fake push service
(`hack/e2e/pushsink`) that decrypts each push the way a browser does.
