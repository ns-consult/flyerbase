// Runs one function of a Firebase app on Flyerbase, without a change to it:
//
//   node dist/src/run-function-main.js ./app/index.js sendNotification
//
// The first argument is the app's module, or the folder of its package, and the
// second the name that it exports the function under. It listens on $PORT (Knative
// sets it; default 8080) for the events that the dispatcher sends, or for the
// calls of Firebase's client SDK if it is an onCall function, a task if it is an
// onTaskDispatched function, or the Auth API's hooks if it is a blocking function. See README.md, "Run a Firebase function as it is".

import type { Server } from "node:http";
import { createRequire } from "node:module";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { useFlyerbaseFirestore } from "./app-firestore.js";
import { exportedFunctions } from "./codebase.js";
import { configWithBucket } from "./firebase-config.js";
import { settleParams } from "./params.js";
import { blocking, blockingServer } from "./run-blocking.js";
import { callable, callServer, hideTokens, readCheckedTokens } from "./run-callable.js";
import { decodesParams, functionServer, runnable } from "./run-function.js";

function stop(message: string, err?: unknown): never {
  console.error(`run-function: ${message}`, ...(err === undefined ? [] : [err]));
  process.exit(1);
}

const [modulePath, name] = process.argv.slice(2);
if (!modulePath || !name) {
  stop(`${modulePath ? "the name of the function is missing" : "the app's module and the name of the function are missing"}\nusage: node dist/src/run-function-main.js <module> <export>`);
}

// What Firebase sets for a function: its libraries and many apps read these.
process.env.GCLOUD_PROJECT ||= process.env.GOOGLE_CLOUD_PROJECT || process.env.FLYERBASE_PROJECT || "";
if (!process.env.GCLOUD_PROJECT) delete process.env.GCLOUD_PROJECT;
process.env.FUNCTION_TARGET ||= name;

const takeBack = readCheckedTokens();
const configBefore = process.env.FIREBASE_CONFIG;
const configToLoad = configWithBucket(process.env);
let app: Record<string, unknown>;
let decodes: boolean;
try {
  const file = createRequire(import.meta.url).resolve(resolve(modulePath));
  useFlyerbaseFirestore(file);
  decodes = await decodesParams(createRequire(file));
  if (configToLoad) process.env.FIREBASE_CONFIG = configToLoad;
  app = (await import(pathToFileURL(file).href)) as Record<string, unknown>;
  settleParams(file);
} catch (err) {
  stop(`can't load the module ${modulePath}:`, err);
}

if (configBefore !== undefined) process.env.FIREBASE_CONFIG = configBefore;
else delete process.env.FIREBASE_CONFIG;

// Node finds only some of a CommonJS module's names; all are on its default.
const commonJS = app.default as Record<string, unknown> | null | undefined;
const has = (o: unknown): o is object => (typeof o === "object" || typeof o === "function") && o !== null && Object.hasOwn(o, name);
// A function in a group of exports has a dotted name, such as admin.cleanUp.
const grouped = name.includes(".") ? exportedFunctions(app).get(name) : undefined;
if (!has(app) && !has(commonJS) && !grouped) stop(`the module ${modulePath} doesn't export ${name}`);

const exported = has(app) ? app[name] : (grouped ?? commonJS![name]);
let server: Server;
let what = "onCall";
try {
  const call = callable(exported);
  if (call) {
    hideTokens();
    server = callServer(name, call, process.env);
  } else {
    takeBack();
    const hook = blocking(name, exported);
    if (hook) what = hook.hook;
    if (hook) {
      server = blockingServer(name, hook);
    } else {
      const run = runnable(name, exported, decodes);
      what = run.what;
      server = functionServer(name, run);
    }
  }
} catch (err) {
  stop((err as Error).message);
}

server.on("error", (err) => stop("can't listen:", err));
server.listen(Number(process.env.PORT || 8080), () => {
  const at = server.address();
  console.log(`run-function: ${name} (${what}) listens on port ${typeof at === "object" && at ? at.port : at}`);
});
// What the function has begun, it finishes.
process.once("SIGTERM", () => server.close(() => process.exit(0)));
