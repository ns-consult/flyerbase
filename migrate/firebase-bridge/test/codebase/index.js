// A Firebase functions codebase with a function of each kind that Flyerbase runs.
// codebase.test.ts turns it into functions.yaml, which cmd/flyerbase's tests deploy.
const { setGlobalOptions } = require("firebase-functions/v2");
const { defineInt, defineSecret } = require("firebase-functions/params");
const { onRequest, onCall } = require("firebase-functions/v2/https");
const { onDocumentCreated, onDocumentDeleted, onDocumentWritten } = require("firebase-functions/v2/firestore");
const { onObjectFinalized } = require("firebase-functions/v2/storage");
const { onTaskDispatched } = require("firebase-functions/v2/tasks");
const { onMessagePublished } = require("firebase-functions/v2/pubsub");
const { auth } = require("firebase-functions/v1");
const { onSchedule } = require("firebase-functions/v2/scheduler");

console.log("the codebase is loaded"); // must not get into the YAML
setGlobalOptions({ region: "europe-west1", maxInstances: 7 });
const least = defineInt("MIN_INSTANCES");
const key = defineSecret("MAIL_KEY");

exports.placeOrder = onCall({ secrets: [key], concurrency: 20 }, (r) => ({ got: r.data }));
exports.webhook = onRequest({ memory: "512MiB", cpu: 1, timeoutSeconds: 30 }, (req, res) => {
  if (req.path === "/fails") throw new Error("a fault of the function");
  res.status(201).json({ path: req.path, query: req.query, body: Buffer.isBuffer(req.body) ? req.body.toString("hex") : req.body, raw: req.rawBody?.toString("hex"), ip: req.ip });
});
exports.insideOnly = onRequest({ invoker: "private" }, (_req, res) => void res.send("ok"));
exports.onOrder = onDocumentCreated({ document: "orders/{id}", retry: true, minInstances: least, serviceAccount: "orders@demo.iam.gserviceaccount.com", labels: { team: "a" } }, () => {});
exports.onGone = onDocumentDeleted({ document: "orders/{id}", database: "shop", vpcConnector: "net" }, () => {});
exports.thumbnail = onObjectFinalized({ bucket: "acme.appspot.com" }, () => {});
exports.everyMorning = onSchedule({ schedule: "0 9 * * 1-5", timeZone: "Europe/Vienna", retryCount: 3, minBackoffSeconds: 5, maxBackoffSeconds: 12 }, () => {});
exports.resizePhoto = onTaskDispatched({ retryConfig: { maxAttempts: 4, minBackoffSeconds: 10, maxDoublings: 1, maxRetrySeconds: 600 }, rateLimits: { maxConcurrentDispatches: 6, maxDispatchesPerSecond: 5 } }, () => {});
exports.sendWelcome = onMessagePublished({ topic: "user-signed-up", retry: true }, () => {});
exports.sayHello = auth.user().onCreate(() => {});
exports.admin = { cleanUp: onSchedule("every 5 minutes", () => {}), audit: { onAny: onDocumentWritten("{c}/{id}", () => {}) } };
