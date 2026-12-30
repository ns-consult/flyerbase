// Writes a Firebase project's users to a file for `flyerbase users import`:
//
//   GOOGLE_CLOUD_PROJECT=acme-prod node dist/src/users-main.js users.json
//
// It uses the application default credentials. Reading the password hashes
// needs the permission firebaseauth.configs.getHashConfig, or Firebase writes
// a placeholder instead of each.

import { open, rename, rm } from "node:fs/promises";
import { initializeApp } from "firebase-admin/app";
import { getAuth } from "firebase-admin/auth";
import { exportUsers } from "./users.js";

const file = process.argv[2];
if (!file) {
  console.error("usage: GOOGLE_CLOUD_PROJECT=ID node dist/src/users-main.js FILE");
  process.exit(1);
}
initializeApp({ projectId: process.env.GOOGLE_CLOUD_PROJECT });
const part = `${file}.part`;
await rm(part, { force: true });
// It has addresses and password hashes in it: only for its owner.
const out = await open(part, "wx", 0o600);
try {
  const n = await exportUsers(getAuth(), async (text) => void (await out.write(text)));
  await out.close();
  await rename(part, file);
  console.log(`exported: ${n}`);
} catch (err) {
  await out.close();
  await rm(part, { force: true });
  throw err;
}
