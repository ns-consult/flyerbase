// The cutover check's entry point (docs/migrating-from-firebase.md, "5. Flip
// reads"). Configuration comes from the environment:
//
//   FLYERBASE_URL, FLYERBASE_AUTH_URL, FLYERBASE_AUDIENCE, FIRESTORE_PROJECT
//                          as for the parity job (parity-main.ts)
//   CUTOVER_NAME           names the check and its stored report (default default)
//   CUTOVER_SCOPE          comma separated: every collection that switches
//   CUTOVER_BOUNDARY       when writes were paused, RFC 3339
//   CUTOVER_LAG_SECONDS    the bridge lag window (default 60)
//   CUTOVER_PAGE_SIZE      documents per page (default 300)
//   CUTOVER_CONCURRENCY    requests at once while listing subcollections (default 8)
//   CUTOVER_GROUPS         "true" when writers record transaction groups: a
//                          group that is not mirrored whole counts against it
//   CUTOVER_GATE           "true" to run no check, and only decide on the
//                          stored report
//   CUTOVER_MAX_AGE_SECONDS  the oldest report the gate accepts (default 900)
//   CUTOVER_PUSHGATEWAY    Prometheus Pushgateway URL; metrics are pushed
//                          to {url}/metrics/job/firebase_cutover/name/{name}
//
// It prints the report as one JSON line. Exit code: 0 verified, and only
// then; 2 different; 3 incomplete, or refused by the gate; 1 when it could
// not run.

import { initializeApp } from "firebase-admin/app";
import { FieldPath, Timestamp, getFirestore } from "firebase-admin/firestore";
import { Flyerbase } from "@flyerbase/web";
import { firestoreSource, type FirestoreLike } from "./backfill.js";
import { cutoverCheck, cutoverMetrics, cutoverPath, mayCutOver, type CutoverReport } from "./cutover.js";
import { firestoreGroupSource, type GroupFirestoreLike } from "./groups.js";
import { readCurrent } from "./mirror.js";
import { googleWorkloadToken } from "./token.js";

const env = (k: string, d?: string) => {
  const v = process.env[k] ?? d;
  if (v === undefined) throw new Error(`${k} is required`);
  return v;
};

async function main(): Promise<number> {
  const db = new Flyerbase({
    url: env("FLYERBASE_URL"),
    token: googleWorkloadToken({ authUrl: env("FLYERBASE_AUTH_URL"), audience: env("FLYERBASE_AUDIENCE", "flyerbase-auth") }),
  });
  const name = env("CUTOVER_NAME", "default");
  const scope = env("CUTOVER_SCOPE", "").split(",").map((s) => s.trim()).filter(Boolean);
  if (process.env.CUTOVER_GATE === "true") {
    const r = (await readCurrent(db, cutoverPath(name))).data() as CutoverReport | undefined;
    const reasons = mayCutOver(r, { scope, maxAgeSeconds: Number(env("CUTOVER_MAX_AGE_SECONDS", "900")) });
    console.log(JSON.stringify({ msg: "cutover gate", name, open: reasons.length === 0, reasons, checkedAt: r?.finishedAt }));
    return reasons.length === 0 ? 0 : 3;
  }
  const app = initializeApp(process.env.FIRESTORE_PROJECT ? { projectId: process.env.FIRESTORE_PROJECT } : undefined);
  const groups = process.env.CUTOVER_GROUPS === "true" ? firestoreGroupSource(getFirestore(app) as unknown as GroupFirestoreLike, (d) => Timestamp.fromDate(d)) : undefined;
  const report = await cutoverCheck({
    groups,
    source: firestoreSource(getFirestore(app) as unknown as FirestoreLike, FieldPath.documentId()),
    db,
    name,
    scope,
    boundary: env("CUTOVER_BOUNDARY"),
    lagSeconds: Number(env("CUTOVER_LAG_SECONDS", "60")),
    pageSize: Number(env("CUTOVER_PAGE_SIZE", "300")),
    concurrency: Number(env("CUTOVER_CONCURRENCY", "8")),
  });
  console.log(JSON.stringify({ msg: "cutover check done", ...report }));
  const gw = process.env.CUTOVER_PUSHGATEWAY;
  if (gw) {
    const url = `${gw.replace(/\/$/, "")}/metrics/job/firebase_cutover/name/${encodeURIComponent(name)}`;
    const res = await fetch(url, { method: "PUT", headers: { "Content-Type": "text/plain; version=0.0.4" }, body: cutoverMetrics(report) });
    if (!res.ok) throw new Error(`pushgateway: ${res.status} ${await res.text()}`);
  }
  return { verified: 0, different: 2, incomplete: 3 }[report.status];
}

main().then(
  (code) => process.exit(code),
  (e) => {
    console.error(JSON.stringify({ msg: "cutover check failed", error: String(e?.stack ?? e) }));
    process.exit(1);
  },
);
