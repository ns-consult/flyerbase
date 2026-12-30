// The client SDKs as an app sets them up, in one place. With FLYERBASE_HOST
// it is production's setup: TLS, and the token of a signed-in user. Without
// it, the endpoint is the Firestore emulator to them, with mockUserToken.
// browser.test.mjs fills in process.env for the browser.
import { initializeApp, _addComponent } from "firebase/app";
import { Component } from "@firebase/component";

const host = process.env.FLYERBASE_HOST;

/** Signs a new user in at the Auth API and returns their token. */
export async function signIn() {
  const res = await fetch(`https://${host}/auth/v1/accounts:signInAnonymously`, { method: "POST" });
  if (!res.ok) throw new Error(`sign-in: ${res.status} ${await res.text()}`);
  return (await res.json()).access_token;
}

let token; // what every app here sends
const userToken = () => (token ??= process.env.USER_TOKEN ? Promise.resolve(process.env.USER_TOKEN) : signIn());

// What the Firestore SDK asks Firebase Auth for. An app that keeps Firebase
// Auth has this from getAuth(); here it gives a Flyerbase token.
const auth = {
  getUid: () => "alice",
  getToken: async (forceRefresh) => {
    if (forceRefresh) token = undefined;
    return { accessToken: await userToken() };
  },
  addAuthTokenListener: (f) => userToken().then(f),
  removeAuthTokenListener: () => {},
};

/** Firestore from sdk (firebase/firestore or its lite). emulator is host:port. */
export function clientFirestore(sdk, name, emulator, settings = {}, signedIn = true) {
  const app = initializeApp({ projectId: "demo", apiKey: "x" }, name);
  if (host) {
    if (signedIn) _addComponent(app, new Component("auth-internal", () => auth, "PUBLIC").setInstantiationMode("EAGER"));
    return sdk.initializeFirestore(app, { ...settings, host, ssl: true });
  }
  const db = sdk.initializeFirestore(app, settings);
  const [h, port] = emulator.split(":");
  sdk.connectFirestoreEmulator(db, h, Number(port), signedIn ? { mockUserToken: { user_id: "alice", sub: "alice" } } : undefined);
  return db;
}

/** A plain REST call, by the same user, or by the emulator's admin. */
export async function rest(emulator, path, init) {
  const [base, bearer] = host ? [`https://${host}`, await userToken()] : [`http://${emulator}`, "owner"];
  return fetch(base + path, { ...init, headers: { ...init.headers, Authorization: `Bearer ${bearer}` } });
}
