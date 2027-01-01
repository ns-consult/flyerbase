// Runs one onRequest function of a Firebase app on Flyerbase, without a change to it:
//
//   node dist/src/run-request-main.js ./app/index.js webhook
//
// It listens on $PORT (Knative sets it; default 8080). A function in a group has
// its name as admin.webhook. See README.md, "Deploy a whole codebase".

import { useFlyerbaseFirestore } from "./app-firestore.js";
import { exportedFunctions } from "./codebase.js";
import { loadApp, moduleFile } from "./load-app.js";
import { requestFunction, requestServer } from "./run-request.js";

function stop(message: string, err?: unknown): never {
  console.error(`run-request: ${message}`, ...(err === undefined ? [] : [err]));
  process.exit(1);
}

const [path, name] = process.argv.slice(2);
if (!path || !name) stop("usage: node dist/src/run-request-main.js <module> <export>");
process.env.FUNCTION_TARGET ||= name;
let app: Record<string, unknown>;
try {
  const file = moduleFile(path);
  useFlyerbaseFirestore(file);
  app = await loadApp(file);
} catch (err) {
  stop(`can't load the module ${path}:`, err);
}
const found = exportedFunctions(app).get(name);
if (found === undefined) stop(`the module ${path} exports no Firebase function ${name}`);
const fn = requestFunction(found);
if (!fn) stop(`${name} isn't made with onRequest of firebase-functions/v2/https`);

const server = requestServer(name, fn);
server.on("error", (err) => stop("can't listen:", err));
server.listen(Number(process.env.PORT || 8080), () => {
  const at = server.address();
  console.log(`run-request: ${name} listens on port ${typeof at === "object" && at ? at.port : at}`);
});
// What the function has begun, it finishes.
process.once("SIGTERM", () => server.close(() => process.exit(0)));
