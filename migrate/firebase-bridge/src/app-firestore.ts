// Points the Firestore of a Firebase app at Flyerbase's Firestore endpoint
// (docs/firestore-api.md), without a change to the app. FLYERBASE_FIRESTORE_URL
// says where that is. The app's getFirestore() and the references in its events
// all come from one class of its own @google-cloud/firestore, which has no
// setting from outside but for an emulator's host, so the kit gives each client
// its host and credentials as it is made.

import { createRequire } from "node:module";
import { podToken } from "./token.js";

interface Client {
  validateAndApplySettings?(settings: Record<string, unknown>): void;
}

const changed = new WeakSet<Client>();

/** What a client uses in place of its own settings. */
function settingsFor(host: string, env: NodeJS.ProcessEnv): Record<string, unknown> {
  if (!env.FLYERBASE_AUTH_URL) throw new Error("FLYERBASE_FIRESTORE_URL needs FLYERBASE_AUTH_URL too, the address of the Auth API");
  const token = podToken(env.FLYERBASE_AUTH_URL);
  // As much of a GoogleAuth as the client uses. The real one can't trade a token at every address in older versions.
  const signer = {
    getRequestHeaders: async () => {
      const headers = { authorization: `Bearer ${await token()}` };
      return Object.assign(new Headers(headers), headers); // newer versions read Headers, older ones a plain object
    },
  };
  const auth = {
    getClient: async () => signer,
    getProjectId: async () => env.GCLOUD_PROJECT ?? env.FLYERBASE_PROJECT,
    getUniverseDomain: async () => "googleapis.com", // it has to be the client's, which is this one
  };
  return { host, ssl: true, auth, preferRest: false };
}

/** What would win over the settings above. */
const own = ["servicePath", "apiEndpoint", "port", "sslCreds", "authClient", "credentials", "keyFilename", "keyFile", "apiKey", "universeDomain", "universe_domain"];

/**
 * Has every Firestore client of the app that file belongs to talk to Flyerbase,
 * if FLYERBASE_FIRESTORE_URL is set. Call it before the app is loaded. It throws
 * if it can't: the app must not go on with Firebase's database then.
 */
export function useFlyerbaseFirestore(file: string, env: NodeJS.ProcessEnv = process.env): void {
  const address = env.FLYERBASE_FIRESTORE_URL;
  if (!address) return;
  const url = URL.canParse(address) ? new URL(address) : undefined;
  if (!url || !["http:", "https:"].includes(url.protocol) || url.pathname !== "/" || url.search || url.username) {
    throw new Error(`FLYERBASE_FIRESTORE_URL ${address}: want https://HOST, or http://HOST:PORT for an emulator`);
  }
  const emulator = env.FIRESTORE_EMULATOR_HOST;
  if (emulator && emulator !== url.host) throw new Error(`FIRESTORE_EMULATOR_HOST is ${emulator}, but FLYERBASE_FIRESTORE_URL is ${address}: unset one of them`);
  if (url.protocol === "http:") {
    env.FIRESTORE_EMULATOR_HOST = url.host;
    return;
  }
  const settings = settingsFor(url.host, env);
  const app = createRequire(file);
  let found = 0;
  for (const from of [() => app, () => createRequire(app.resolve("firebase-admin"))]) {
    let client: Client | undefined;
    try {
      client = (from()("@google-cloud/firestore") as { Firestore?: { prototype: Client } }).Firestore?.prototype;
    } catch {
      continue; // an app may have it in one of these places only
    }
    const apply = client?.validateAndApplySettings;
    if (!client || !apply) throw new Error("FLYERBASE_FIRESTORE_URL: the kit doesn't know this version of @google-cloud/firestore");
    found++;
    if (changed.has(client)) continue;
    changed.add(client);
    client.validateAndApplySettings = function (given) {
      const rest = Object.fromEntries(Object.entries(given).filter(([name]) => !own.includes(name)));
      apply.call(this, { ...rest, ...settings });
    };
  }
  if (found === 0) throw new Error("FLYERBASE_FIRESTORE_URL: no firebase-admin is found beside the app. One that is bundled into the app's own file can't be pointed at Flyerbase");
}
