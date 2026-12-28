// The parity check: compares Firestore with what Flyerbase holds, document
// by document, and reports the paths that differ (docs/migrating-from-firebase.md,
// "3. Mirror"). It proves the mirror is complete before reads flip, and again
// before the forward bridge is turned off at stage 8.

import type { Data, Flyerbase } from "@flyerbase/web";
import { timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import { hashData } from "./mirror.js";
import { childCollections, isBridgeCollection, type Source, type SourceDoc } from "./backfill.js";
import { flyerbaseInventory } from "./inventory.js";
import { pool } from "./pool.js";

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
  /**
   * False when a part of either side could not be listed, so that there may
   * be collections and documents this report says nothing about.
   */
  complete: boolean;
  /** What could not be listed, up to maxUnlisted. */
  unlisted: Unlisted[];
}

/** A part of one side's inventory that could not be listed. */
export interface Unlisted {
  side: "firestore" | "flyerbase";
  /** The collection whose documents or subcollections are not known; "" for the root collections. */
  path: string;
  error: string;
}

const maxUnlisted = 100;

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
  /** Collections to compare; default every root collection of either side. */
  collections?: string[];
  /** Also compare each document's subcollections. Default true. */
  subcollections?: boolean;
  /**
   * The bridge lag window in seconds. Documents changed in Firestore more
   * recently are skipped, and candidates are read again this long after the
   * scan, so writes in flight are not reported. Default 60.
   */
  lagSeconds?: number;
  /**
   * Count Firestore documents written after this time as skipped, too: the
   * moment writes were paused, for a check that must not compare a moving
   * target.
   */
  boundary?: string;
  /** Read Flyerbase at least as new as this version of the log. Default: as the projection has it. */
  minVersion?: number;
  /** Documents per page on each side. Default 300 (at most 1000 for Flyerbase). */
  pageSize?: number;
  /** Requests in flight while listing subcollections. Default 8. */
  concurrency?: number;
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
 * Collections are listed on both sides, below missing documents too, so one
 * that only one side has is compared as well. If a listing fails, the report
 * says what is not covered; a failure to read documents fails the run.
 */
export async function parity(opts: ParityOptions): Promise<ParityReport> {
  const now = opts.now ?? Date.now;
  const sleep = opts.sleep ?? ((ms) => new Promise<void>((r) => setTimeout(r, ms)));
  const lagMs = (opts.lagSeconds ?? 60) * 1000;
  const boundary = opts.boundary === undefined ? Infinity : Date.parse(opts.boundary);
  if (Number.isNaN(boundary)) throw new Error(`boundary ${JSON.stringify(opts.boundary)} is not a time`);
  const cutoffNow = () => Math.min(now() - lagMs, boundary);
  const pageSize = opts.pageSize ?? 300;
  const sub = opts.subcollections ?? true;
  const maxPaths = opts.maxPaths ?? 1000;
  const startedAt = new Date(now()).toISOString();

  const counts: Record<string, CollectionCounts> = {};
  const candidates: Difference[] = [];
  const concurrency = Math.max(1, opts.concurrency ?? 8);
  const target = flyerbaseInventory(opts.db);
  const unlisted: Unlisted[] = [];
  let complete = true;
  const list = async (side: Unlisted["side"], path: string, fn: () => Promise<string[]>): Promise<string[]> => {
    try {
      return await fn();
    } catch (e) {
      complete = false;
      if (unlisted.length < maxUnlisted) unlisted.push({ side, path, error: String(e) });
      return [];
    }
  };
  /** The union of both sides, in Firestore's order first. */
  const both = async (path: string, firestore: () => Promise<string[]>, flyerbase: () => Promise<string[]>) => {
    const [a, b] = await Promise.all([list("firestore", path, firestore), list("flyerbase", path, flyerbase)]);
    return [...new Set([...a, ...b])];
  };
  const roots = async () =>
    (await both("", () => opts.source.collections(), () => target.collections())).filter((c) => !isBridgeCollection(c));
  const stack = [...(opts.collections ?? (await roots()))].reverse();
  const seen = new Set<string>();
  while (stack.length > 0) {
    const coll = stack.pop()!;
    if (seen.has(coll)) continue;
    seen.add(coll);
    const c = (counts[coll] = zero());
    const fb = await flyerbaseHashes(opts.db, coll, Math.min(pageSize, 1000), opts.minVersion);
    c.flyerbase = fb.size;
    const held = [...fb.keys()];
    const cutoff = cutoffNow();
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
      if (docs.length < pageSize) break;
      after = docs[docs.length - 1].path.slice(coll.length + 1);
    }
    for (const id of fb.keys()) candidates.push({ path: `${coll}/${id}`, kind: "missing_in_firestore" });
    if (sub) {
      const children = await both(
        coll,
        () => childCollections(opts.source, coll, concurrency),
        async () => {
          const ids = [...held, ...(await target.missing(coll))];
          const found: string[][] = [];
          await pool([...ids.keys()], concurrency, async (i) => {
            found[i] = await target.collections(`${coll}/${ids[i]}`);
          });
          return found.flat();
        },
      );
      for (const ch of children.reverse()) stack.push(ch);
    }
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
    if (src && millis(src.updateTime) > cutoffNow()) {
      c.skipped++;
      continue;
    }
    const snap = await opts.db.doc(cand.path).get({ minVersion: opts.minVersion, source: "server" });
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
    complete,
    unlisted,
  };
  if (opts.store ?? true) {
    // Collection names may hold "/", which a document field name may not.
    const stored = { ...report, collections: Object.entries(counts).map(([collection, n]) => ({ collection, ...n })) };
    await opts.db.doc(`${parityCollection}/${opts.name}`).set(stored as unknown as Data);
  }
  return report;
}

/** The ids and content hashes of every document in a Flyerbase collection. */
async function flyerbaseHashes(db: Flyerbase, coll: string, limit: number, minVersion?: number): Promise<Map<string, string>> {
  const out = new Map<string, string>();
  let q = db.collection(coll).limit(limit);
  for (;;) {
    const snap = await q.get({ minVersion });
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
    "# HELP firebase_parity_complete 1 when both sides could be listed in full, 0 when a part is not covered.",
    "# TYPE firebase_parity_complete gauge",
    `firebase_parity_complete ${r.complete ? 1 : 0}`,
    "# HELP firebase_parity_last_run_timestamp_seconds When the run finished.",
    "# TYPE firebase_parity_last_run_timestamp_seconds gauge",
    `firebase_parity_last_run_timestamp_seconds ${Math.floor(Date.parse(r.finishedAt) / 1000)}`,
  );
  return lines.join("\n") + "\n";
}
