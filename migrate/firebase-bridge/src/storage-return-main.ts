// The way back for a Storage slice (docs/migrating-from-firebase.md, "Storage
// and the way back"). Configuration comes from the environment:
//
//   FLYERBASE_URL, FLYERBASE_AUTH_URL, FLYERBASE_AUDIENCE, FIRESTORE_PROJECT
//                          as for the parity job (parity-main.ts)
//   FLYERBASE_STORAGE_URL  Storage API base URL (default FLYERBASE_URL)
//   STORAGE_STEP           "baseline", run when uploads move to Flyerbase, or
//                          "return", run to go back
//   STORAGE_NAME           names the slice and its stored reports (default default)
//   STORAGE_FIREBASE_BUCKET, STORAGE_BUCKET
//                          the Firebase bucket and the Flyerbase bucket
//   STORAGE_PREFIX         the folder that moves, with a slash at its end
//                          (default: the whole bucket)
//   STORAGE_METADATA       comma separated: the custom metadata that is mirrored
//   STORAGE_REFERENCES     comma separated: the Firestore collections whose
//                          documents name objects; their subcollections are read too
//
// Names are the same in both buckets; for others, call storageReturn yourself.
// It prints the report as one JSON line. Exit code: 0 equal, or ready; 3 not,
// with the reasons in the report; 1 when it could not run.

import { initializeApp } from "firebase-admin/app";
import { FieldPath, getFirestore } from "firebase-admin/firestore";
import { getStorage } from "firebase-admin/storage";
import { Flyerbase } from "@flyerbase/web";
import { firestoreSource, type FirestoreLike } from "./backfill.js";
import { StorageClient } from "./storage.js";
import { objectReferences, startStorageSwitch, storageReturn, type GcsWritableBucket } from "./storage-return.js";
import { googleWorkloadToken } from "./token.js";

const env = (k: string, d?: string) => {
  const v = process.env[k] ?? d;
  if (v === undefined) throw new Error(`${k} is required`);
  return v;
};
const list = (k: string) => env(k, "").split(",").map((s) => s.trim()).filter(Boolean);

async function main(): Promise<number> {
  const step = env("STORAGE_STEP");
  if (step !== "baseline" && step !== "return") throw new Error("STORAGE_STEP must be baseline or return");
  const url = env("FLYERBASE_URL");
  const token = googleWorkloadToken({ authUrl: env("FLYERBASE_AUTH_URL"), audience: env("FLYERBASE_AUDIENCE", "flyerbase-auth") });
  const app = initializeApp(process.env.FIRESTORE_PROJECT ? { projectId: process.env.FIRESTORE_PROJECT } : undefined);
  const firebaseBucket = env("STORAGE_FIREBASE_BUCKET");
  const keys = list("STORAGE_METADATA");
  const slice = {
    name: env("STORAGE_NAME", "default"),
    db: new Flyerbase({ url, token }),
    storage: new StorageClient({ url: env("FLYERBASE_STORAGE_URL", url), token }),
    firebase: getStorage(app).bucket(firebaseBucket) as unknown as GcsWritableBucket,
    bucket: env("STORAGE_BUCKET"),
    prefix: env("STORAGE_PREFIX", "") || undefined,
    metadata: keys.length > 0 ? { keys } : undefined,
  };
  if (step === "baseline") {
    const { baseline, report } = await startStorageSwitch(slice);
    console.log(JSON.stringify({ msg: "storage baseline", ...baseline, report }));
    return baseline.equal ? 0 : 3;
  }
  const collections = list("STORAGE_REFERENCES");
  const report = await storageReturn({
    ...slice,
    firebaseBucket,
    references: collections.length > 0 ? objectReferences(firestoreSource(getFirestore(app) as unknown as FirestoreLike, FieldPath.documentId()), collections) : undefined,
  });
  console.log(JSON.stringify({ msg: "storage return", ...report }));
  return report.ready ? 0 : 3;
}

main().then(
  (code) => process.exit(code),
  (e) => {
    console.error(JSON.stringify({ msg: "storage return failed", error: String(e?.stack ?? e) }));
    process.exit(1);
  },
);
