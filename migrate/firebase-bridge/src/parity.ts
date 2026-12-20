// The parity check: compares Firestore with what Flyerbase holds, document
// by document, and reports the paths that differ (docs/migrating-from-firebase.md,
// "3. Mirror"). It proves the mirror is complete before reads flip, and again
// before the forward bridge is turned off at stage 8.

import type { Data, Flyerbase } from "@flyerbase/web";
import { timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import { hashData } from "./mirror.js";
import type { Source, SourceDoc } from "./backfill.js";

/** How a path differs. */
export type DiffKind = "missing_in_flyerbase" | "missing_in_firestore" | "content_differs";

export interface Difference {
  path: string;
  kind: DiffKind;
}

/** Counts for one collection. */
export interface CollectionCounts {
  /** Documents read on each side. */
  firestore: number;
  flyerbase: number;
  /** Equal on both sides. */
  matched: number;
  /** Changed in Firestore inside the lag window, so not compared. */
  skipped: number;
  missing_in_flyerbase: number;
  missing_in_firestore: number;
  content_differs: number;
}

/** The result of a run, also stored at _mirror_parity/{name}. */
export interface ParityReport {
  name: string;
  startedAt: string;
  finishedAt: string;
  lagSeconds: number;
  /** Differences confirmed by the second read, all collections. */
  total: number;
  collections: Record<string, CollectionCounts>;
  /** Up to maxPaths of the differing paths, in walk order. */
  differences: Difference[];
  /** True when there were more differences than maxPaths. */
  truncated: boolean;
}

/** A source that can also read one document, for the confirm pass. */
export interface ParitySource extends Source {
  get(path: string): Promise<SourceDoc | undefined>;
}

export interface ParityOptions {
  source: ParitySource;
  /** A client signed in as the bridge workload, which may list every mirrored collection. */
  db: Flyerbase;
  /** Names the run; the report is stored at _mirror_parity/{name}. */
  name: string;
  /** Collections to compare; default every root collection in Firestore. */
  collections?: string[];
  /** Also compare each document's subcollections. Default true. */
  subcollections?: boolean;
  /**
   * The bridge lag window in seconds. Documents changed in Firestore more
   * recently are skipped, and candidates are read again this long after the
   * scan, so writes in flight are not reported. Default 60.
   */
  lagSeconds?: number;
  /** Documents per page on each side. Default 300 (at most 1000 for Flyerbase). */
  pageSize?: number;
  /** Paths kept in the report. Default 1000. */
  maxPaths?: number;
  /** Store the report at _mirror_parity/{name}. Default true. */
  store?: boolean;
  /** The clock, for tests. */
  now?: () => number;
  /** Waits between the scan and the confirm pass, for tests. */
  sleep?: (ms: number) => Promise<void>;
}

export const parityCollection = "_mirror_parity";

const zero = (): CollectionCounts => ({
  firestore: 0,
  flyerbase: 0,
  matched: 0,
  skipped: 0,
  missing_in_flyerbase: 0,
  missing_in_firestore: 0,
  content_differs: 0,
});

/** The commit time of a source document in milliseconds. */
function millis(t: TimestampLike | string): number {
  return Date.parse(typeof t === "string" ? t : timestampString(t));
}

/** The hash the bridge would have written for a Firestore document. */
export function sourceHash(d: SourceDoc): string {
  return hashData(toFlyerbase(d.data) as Data);
}

/** The difference between a source document and a Flyerbase hash, if any. */
function diff(src: SourceDoc | undefined, fbHash: string | undefined): DiffKind | undefined {
  if (!src && fbHash === undefined) return undefined;
  if (!src) return "missing_in_firestore";
  if (fbHash === undefined) return "missing_in_flyerbase";
  return sourceHash(src) === fbHash ? undefined : "content_differs";
}

/**
 * parity compares every document of the chosen collections. Each collection
 * is compared by id: the Flyerbase side is read into a map of id to hash
 * (about 100 bytes a document), then Firestore is paged against it, so the
 * two sides need not sort ids the same way. Paths that differ are read
 * again on both sides after the lag window, and only those still differing
 * are reported.
 *
 * A subcollection that exists only in Flyerbase is not found, since the
 * Data API does not list collections.
 */
export async function parity(opts: ParityOptions): Promise<ParityReport> {
  const now = opts.now ?? Date.now;
  const sleep = opts.sleep ?? ((ms) => new Promise<void>((r) => setTimeout(r, ms)));
  const lagMs = (opts.lagSeconds ?? 60) * 1000;
  const pageSize = opts.pageSize ?? 300;
  const sub = opts.subcollections ?? true;
  const maxPaths = opts.maxPaths ?? 1000;
  const startedAt = new Date(now()).toISOString();

  const counts: Record<string, CollectionCounts> = {};
  const candidates: Difference[] = [];
  const stack = [...(opts.collections ?? (await opts.source.collections()))].reverse();
  const seen = new Set<string>();
  while (stack.length > 0) {
    const coll = stack.pop()!;
    if (seen.has(coll)) continue;
    seen.add(coll);
    const c = (counts[coll] = zero());
    const fb = await flyerbaseHashes(opts.db, coll, Math.min(pageSize, 1000));
    c.flyerbase = fb.size;
    const children: string[] = [];
    const cutoff = now() - lagMs;
    let after: string | undefined;
    for (;;) {
      const docs = await opts.source.page(coll, after, pageSize);
      for (const d of docs) {
        c.firestore++;
        const id = d.path.slice(coll.length + 1);
        const h = fb.get(id);
        fb.delete(id);
        if (millis(d.updateTime) > cutoff) {
          c.skipped++;
          continue;
        }
        const k = diff(d, h);
        if (k) candidates.push({ path: d.path, kind: k });
        else c.matched++;
      }
      if (sub) for (const d of docs) children.push(...(await opts.source.collections(d.path)));
      if (docs.length < pageSize) break;
      after = docs[docs.length - 1].path.slice(coll.length + 1);
    }
    for (const id of fb.keys()) candidates.push({ path: `${coll}/${id}`, kind: "missing_in_firestore" });
    for (const ch of children.reverse()) stack.push(ch);
  }

  // The confirm pass: a write the bridge had not applied yet, or a delete,
  // looks like a difference in the scan. Read each candidate again once the
  // lag window has passed.
  const differences: Difference[] = [];
  let total = 0;
  if (candidates.length > 0 && lagMs > 0) await sleep(lagMs);
  for (const cand of candidates) {
    const coll = cand.path.slice(0, cand.path.lastIndexOf("/"));
    const c = counts[coll];
    const src = await opts.source.get(cand.path);
    if (src && millis(src.updateTime) > now() - lagMs) {
      c.skipped++;
      continue;
    }
    const snap = await opts.db.doc(cand.path).get();
    if (!src && !snap.exists) continue; // deleted on both sides since the scan
    const k = diff(src, snap.exists ? hashData(snap.data()) : undefined);
    if (!k) {
      c.matched++;
      continue;
    }
    c[k]++;
    total++;
    if (differences.length < maxPaths) differences.push({ path: cand.path, kind: k });
  }

  const report: ParityReport = {
    name: opts.name,
    startedAt,
    finishedAt: new Date(now()).toISOString(),
    lagSeconds: lagMs / 1000,
    total,
    collections: counts,
    differences,
    truncated: total > differences.length,
  };
  if (opts.store ?? true) {
    // Collection names may hold "/", which a document field name may not.
    const stored = { ...report, collections: Object.entries(counts).map(([collection, n]) => ({ collection, ...n })) };
    await opts.db.doc(`${parityCollection}/${opts.name}`).set(stored as unknown as Data);
  }
  return report;
}

/** The ids and content hashes of every document in a Flyerbase collection. */
async function flyerbaseHashes(db: Flyerbase, coll: string, limit: number): Promise<Map<string, string>> {
  const out = new Map<string, string>();
  let q = db.collection(coll).limit(limit);
  for (;;) {
    const snap = await q.get();
    for (const d of snap.docs) out.set(d.id, hashData(d.data()));
    if (!snap.nextCursor || snap.size < limit) return out;
    q = db.collection(coll).limit(limit).startAfter(snap.nextCursor);
  }
}

/** The report as Prometheus text, for a Pushgateway. */
export function parityMetrics(r: ParityReport): string {
  const lines = [
    "# HELP firebase_parity_differences Documents that differ between Firestore and Flyerbase, by kind.",
    "# TYPE firebase_parity_differences gauge",
  ];
  const label = (s: string) => s.replace(/\\/g, "\\\\").replace(/"/g, '\\"').replace(/\n/g, "\\n");
  for (const [coll, c] of Object.entries(r.collections)) {
    for (const k of ["missing_in_flyerbase", "missing_in_firestore", "content_differs"] as const) {
      lines.push(`firebase_parity_differences{collection="${label(coll)}",kind="${k}"} ${c[k]}`);
    }
  }
  lines.push(
    "# HELP firebase_parity_documents Documents compared, by side.",
    "# TYPE firebase_parity_documents gauge",
  );
  for (const [coll, c] of Object.entries(r.collections)) {
    lines.push(`firebase_parity_documents{collection="${label(coll)}",side="firestore"} ${c.firestore}`);
    lines.push(`firebase_parity_documents{collection="${label(coll)}",side="flyerbase"} ${c.flyerbase}`);
  }
  lines.push(
    "# HELP firebase_parity_skipped Documents changed inside the lag window, not compared.",
    "# TYPE firebase_parity_skipped gauge",
  );
  for (const [coll, c] of Object.entries(r.collections)) lines.push(`firebase_parity_skipped{collection="${label(coll)}"} ${c.skipped}`);
  lines.push(
    "# HELP firebase_parity_total Differences in all collections.",
    "# TYPE firebase_parity_total gauge",
    `firebase_parity_total ${r.total}`,
    "# HELP firebase_parity_last_run_timestamp_seconds When the run finished.",
    "# TYPE firebase_parity_last_run_timestamp_seconds gauge",
    `firebase_parity_last_run_timestamp_seconds ${Math.floor(Date.parse(r.finishedAt) / 1000)}`,
  );
  return lines.join("\n") + "\n";
}
