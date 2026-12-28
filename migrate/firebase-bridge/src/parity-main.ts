// The parity CronJob's entry point. Configuration comes from the environment:
//
//   FLYERBASE_URL          Data API base URL
//   FLYERBASE_AUTH_URL     Auth API base URL, for the workload token
//   FLYERBASE_AUDIENCE     audience of the Google ID token (default flyerbase-auth)
//   FIRESTORE_PROJECT      Firebase project to read (default: the ambient one)
//   PARITY_NAME            names the run and its stored report (default default)
//   PARITY_COLLECTIONS     comma separated; default every root collection
//   PARITY_SUBCOLLECTIONS  "false" to skip subcollections
//   PARITY_LAG_SECONDS     the bridge lag window (default 60)
//   PARITY_PAGE_SIZE       documents per page (default 300)
//   PARITY_GROUPS          "true" to also look for transaction groups that are
//                          not mirrored whole (firebase_groups_*)
//   PARITY_PUSHGATEWAY     Prometheus Pushgateway URL; metrics are pushed
//                          to {url}/metrics/job/firebase_parity/name/{name}
//
// It prints the report as one JSON line. It exits 0 when it ran, whatever it
// found, so the CronJob does not retry a report; alert on the metrics or the
// stored report instead. It exits 1 when it could not run.

import { initializeApp } from "firebase-admin/app";
import { FieldPath, Timestamp, getFirestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import { firestoreSource, type FirestoreLike } from "./backfill.js";
import { parity, parityMetrics } from "./parity.js";
import { firestoreGroupSource, groupMetrics, outstandingGroups, type GroupFirestoreLike } from "./groups.js";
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
  const collections = process.env.PARITY_COLLECTIONS?.split(",").map((s) => s.trim()).filter(Boolean);
  const name = env("PARITY_NAME", "default");
  const report = await parity({
    source: firestoreSource(getFirestore(app) as unknown as FirestoreLike, FieldPath.documentId()),
    db,
    name,
    collections: collections?.length ? collections : undefined,
    subcollections: process.env.PARITY_SUBCOLLECTIONS !== "false",
    lagSeconds: Number(env("PARITY_LAG_SECONDS", "60")),
    pageSize: Number(env("PARITY_PAGE_SIZE", "300")),
  });
  console.log(JSON.stringify({ msg: "parity done", ...report }));
  let metrics = parityMetrics(report);
  if (process.env.PARITY_GROUPS === "true") {
    const open = await outstandingGroups(firestoreGroupSource(getFirestore(app) as unknown as GroupFirestoreLike, (d) => Timestamp.fromDate(d)), db);
    console.log(JSON.stringify({ msg: "outstanding groups", ...open }));
    metrics += groupMetrics(open);
  }
  const gw = process.env.PARITY_PUSHGATEWAY;
  if (gw) {
    const url = `${gw.replace(/\/$/, "")}/metrics/job/firebase_parity/name/${encodeURIComponent(name)}`;
    const res = await fetch(url, { method: "PUT", headers: { "Content-Type": "text/plain; version=0.0.4" }, body: metrics });
    if (!res.ok) throw new Error(`pushgateway: ${res.status} ${await res.text()}`);
  }
}

main().catch((e) => {
  console.error(JSON.stringify({ msg: "parity failed", error: String(e?.stack ?? e) }));
  process.exit(1);
});
