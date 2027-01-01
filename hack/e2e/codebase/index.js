// A Firebase functions codebase with one function of each of eight kinds. hack/e2e.sh
// deploys it and has each of them called.
const { onRequest, onCall } = require("firebase-functions/v2/https");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");
const { onSchedule } = require("firebase-functions/v2/scheduler");
const { onMessagePublished } = require("firebase-functions/v2/pubsub");
const { onTaskDispatched } = require("firebase-functions/v2/tasks");
const { beforeUserSignedIn, HttpsError } = require("firebase-functions/v2/identity");
const { auth } = require("firebase-functions/v1");

exports.placeOrder = onCall((r) => ({ item: r.data.item, uid: r.auth?.uid ?? null }));
exports.webhook = { onPaid: onRequest((req, res) => void res.json({ url: req.url, prefix: req.get("x-forwarded-prefix") })) };
exports.onOrder = onDocumentCreated("events/{id}", (e) => console.log(`onOrder saw ${e.params.id}: ${e.data.get("title")}`));
exports.everyMinute = onSchedule("every 1 minutes", () => console.log("everyMinute ran"));
exports.resizePhoto = onTaskDispatched({ retryConfig: { maxAttempts: 2 } }, (r) => console.log(`resizePhoto got ${r.data.photo}`));
exports.welcome = onMessagePublished({ topic: "user-signed-up", secrets: ["GREETING"] }, (e) =>
  console.log(`welcome got ${e.data.message.json.uid} ${e.data.message.attributes.plan} ${process.env.GREETING}`));
exports.greetUser = auth.user().onCreate((user) => console.log(`greetUser saw ${user.uid}`));
// The Auth API asks it at every sign-in with a provider (hooks in hack/e2e.sh), and waits for 2 seconds.
exports.vetSignIn = beforeUserSignedIn({ minInstances: 1 }, ({ data: user }) => {
  const account = user.providerData[0].uid;
  if (account.endsWith(":mallory")) throw new HttpsError("permission-denied", "mallory isn't welcome");
  return { sessionClaims: { vetted: account } };
});
