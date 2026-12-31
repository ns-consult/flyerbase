// The backfill Job's entry point. Configuration comes from the environment:
//
//   FLYERBASE_URL        Data API base URL
//   FLYERBASE_AUTH_URL   Auth API base URL, for the workload token
//   FLYERBASE_AUDIENCE   audience of the Google ID token (default flyerbase-auth)
//   FIRESTORE_PROJECT    Firebase project to read (default: the ambient one)
//   MIRROR_SOURCE        the Firestore database's name for the records of where a
//                        change came from (default: keep none)
//   BACKFILL_NAME        names the run and its cursor (default default)
//   BACKFILL_COLLECTIONS comma separated; default every root collection
//   BACKFILL_SUBCOLLECTIONS  "false" to skip subcollections
//   BACKFILL_PAGE_SIZE, BACKFILL_CONCURRENCY, BACKFILL_PER_TRANSACTION, BACKFILL_RATE
//
// It reads Firestore and signs in to Flyerbase with the pod's workload
// identity (the GKE metadata server), and exits non-zero on failure so the
// Job retries; the cursor makes the retry resume.

import { initializeApp } from "firebase-admin/app";
import { FieldPath, getFirestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import { backfill, firestoreSource, type FirestoreLike } from "./backfill.js";
import { Mirror } from "./mirror.js";
import { googleWorkloadToken } from "./token.js";

const env = (k: string, d?: string) => {
  const v = process.env[k] ?? d;
  if (v === undefined) throw new Error(`${k} is required`);
  return v;
};

async function main() {
  const app = initializeApp(process.env.FIRESTORE_PROJECT ? { projectId: process.env.FIRESTORE_PROJECT } : undefined);
  const db = new Flyerbase({
    url: env("FLYERBASE_URL"),
    token: googleWorkloadToken({ authUrl: env("FLYERBASE_AUTH_URL"), audience: env("FLYERBASE_AUDIENCE", "flyerbase-auth") }),
  });
  const collections = process.env.BACKFILL_COLLECTIONS?.split(",").map((s) => s.trim()).filter(Boolean);
  const started = Date.now();
  const cur = await backfill({
    source: firestoreSource(getFirestore(app) as unknown as FirestoreLike, FieldPath.documentId()),
    mirror: new Mirror({ db, origins: process.env.MIRROR_SOURCE ? { source: process.env.MIRROR_SOURCE } : undefined }),
    name: env("BACKFILL_NAME", "default"),
    collections: collections?.length ? collections : undefined,
    subcollections: process.env.BACKFILL_SUBCOLLECTIONS !== "false",
    pageSize: Number(env("BACKFILL_PAGE_SIZE", "300")),
    concurrency: Number(env("BACKFILL_CONCURRENCY", "8")),
    perTransaction: Number(env("BACKFILL_PER_TRANSACTION", "20")),
    ratePerSecond: Number(env("BACKFILL_RATE", "0")),
    onProgress: (p) => console.log(JSON.stringify({ msg: "backfill page", collection: p.collection, lastId: p.lastId, page: p.page, counts: p.counts })),
  });
  console.log(JSON.stringify({ msg: "backfill done", seconds: Math.round((Date.now() - started) / 1000), collections: cur.done.length, counts: cur.counts }));
}

main().catch((e) => {
  console.error(JSON.stringify({ msg: "backfill failed", error: String(e?.stack ?? e) }));
  process.exit(1);
});
