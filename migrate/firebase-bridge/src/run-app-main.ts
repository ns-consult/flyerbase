// Runs the functions of an app from its packed folder (app-files.ts):
//
//   node dist/src/run-app-main.js /functions/files.json.gz
//
// It listens on $PORT (default 8080), with each function at /{name}. What is in the
// environment is the app's, its secrets too. See ADR-0025.

import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { useFlyerbaseFirestore } from "./app-firestore.js";
import { entryOf, unpack } from "./app-files.js";
import { loadApp } from "./load-app.js";
import { appServer } from "./run-app.js";
import { hideTokens, readCheckedTokens } from "./run-callable.js";

const [path] = process.argv.slice(2);
if (!path) {
  console.error("usage: node dist/src/run-app-main.js <files.json.gz>");
  process.exit(1);
}

hideTokens();
readCheckedTokens(); // onCall functions get only tokens that were checked; nothing else reads them
let app: Record<string, unknown> = {};
let broken: string | undefined;
try {
  const dir = mkdtempSync(join(tmpdir(), "app-"));
  // The platform's variables and the app's secrets win over the files.
  for (const [k, v] of Object.entries(unpack(readFileSync(path), dir, process.env.FLYERBASE_ENV))) process.env[k] ??= v;
  useFlyerbaseFirestore(entryOf(dir));
  app = await loadApp(entryOf(dir));
} catch (err) {
  broken = "it doesn't load";
  console.error("the functions can't be loaded:", err);
}
// A promise that nobody waits for ends a process of Node. One function's slip isn't to stop the others.
process.on("unhandledRejection", (err) => console.error("a promise failed and nothing handled it:", err));

const timeout = Number(process.env.FLYERBASE_FUNCTION_TIMEOUT_SECONDS || 60) * 1000;
const { server, served, notes } = appServer(app, { env: process.env, timeout, broken });
for (const n of notes) console.error(`note: ${n}`);
server.on("error", (err) => {
  console.error("can't listen:", err);
  process.exit(1);
});
server.listen(Number(process.env.PORT || 8080), () => console.log(`functions: ${served.join(", ") || "none"}`));
// What a function has begun, it finishes.
process.once("SIGTERM", () => server.close(() => process.exit(0)));
