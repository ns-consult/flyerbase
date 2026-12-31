// The reverse bridge Function's entry point. Configuration comes from the
// environment:
//
//   PORT                 listen port (Knative sets it; default 8080)
//   FLYERBASE_URL        Data API base URL
//   FLYERBASE_AUTH_URL   Auth API base URL, for the workload token
//   FLYERBASE_AUDIENCE   audience of the Google ID token (default flyerbase-auth)
//   FIRESTORE_PROJECT    Firebase project to write (default: the ambient one)
//   MIRROR_SOURCE        the Firestore database's name for the records of where a
//                        change came from (default: keep none)
//   REVERSE_ATOMIC_GROUPS  "true" to keep every Flyerbase transaction whole for
//                        readers of Firestore. The data service must be able to
//                        list a document's commits
//   REVERSE_COLLECTIONS  with atomic groups: the root collections the slice's
//                        Functions cover, comma-separated (default: all)
//
// It writes Firestore and signs in to Flyerbase as the firebase-bridge
// workload with the pod's Google identity, like the backfill. Changes made
// by that workload are echoes and are dropped.

import { initializeApp } from "firebase-admin/app";
import { FieldValue, GeoPoint, Timestamp, getFirestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import { FirestoreMirror, ReverseBridge, type FsLike } from "./reverse.js";
import { reverseServer } from "./reverse-server.js";
import { googleWorkloadToken } from "./token.js";

const env = (k: string, d?: string) => {
  const v = process.env[k] ?? d;
  if (v === undefined) throw new Error(`${k} is required`);
  return v;
};

const app = initializeApp(process.env.FIRESTORE_PROJECT ? { projectId: process.env.FIRESTORE_PROJECT } : undefined);
const db = new Flyerbase({
  url: env("FLYERBASE_URL"),
  token: googleWorkloadToken({ authUrl: env("FLYERBASE_AUTH_URL"), audience: env("FLYERBASE_AUDIENCE", "flyerbase-auth") }),
});
const roots = process.env.REVERSE_COLLECTIONS?.split(",").map((c) => c.trim()).filter(Boolean);
const bridge = new ReverseBridge({
  db,
  origins: process.env.MIRROR_SOURCE ? { source: process.env.MIRROR_SOURCE } : undefined,
  atomicGroups: process.env.REVERSE_ATOMIC_GROUPS === "true" && { include: (p) => !roots || roots.includes(p.split("/")[0]) },
  firestore: new FirestoreMirror({
    firestore: getFirestore(app) as unknown as FsLike,
    conflicts: db,
    values: { timestamp: (s, n) => new Timestamp(s, n), geoPoint: (lat, lng) => new GeoPoint(lat, lng), vector: (v) => FieldValue.vector(v) },
  }),
});
reverseServer(bridge, {
  onOutcome: (e, outcome, err) =>
    console.log(JSON.stringify({ msg: "reverse bridge", subject: e.subject, type: e.type, outcome, ...(err ? { error: String(err) } : {}) })),
}).listen(Number(env("PORT", "8080")));
