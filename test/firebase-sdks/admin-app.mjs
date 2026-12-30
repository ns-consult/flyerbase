// The Admin SDK as an app sets it up, in one place. With FLYERBASE_HOST it is
// production's setup (docs/firestore-api.md#a-server-with-the-admin-sdk): TLS
// and application default credentials. Without it, FIRESTORE_EMULATOR_HOST
// points it at the endpoint as at the Firestore emulator.
import { applicationDefault, initializeApp } from "firebase-admin/app";
import { getFirestore } from "firebase-admin/firestore";

const host = process.env.FLYERBASE_HOST;
if (!host) process.env.FIRESTORE_EMULATOR_HOST ??= "127.0.0.1:8091";

// With a key file it is the setup of an app that still uses other Firebase
// services with its own credentials.
export function adminFirestore(name, keyFilename) {
  if (!host) return getFirestore(initializeApp({ projectId: "demo" }, name));
  const app = initializeApp({ projectId: "demo", credential: applicationDefault() }, name);
  const db = getFirestore(app);
  db.settings(keyFilename ? { host, ssl: true, keyFilename } : { host, ssl: true });
  return db;
}
