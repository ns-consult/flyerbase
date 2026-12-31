// The parity check: compares Firestore with what Flyerbase holds, document
// by document, and reports the paths that differ (docs/migrating-from-firebase.md,
// "3. Mirror"). It proves the mirror is complete before reads flip, and again
// before the forward bridge is turned off at stage 8.

import type { Data, Flyerbase } from "@flyerbase/web";
import { timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import { hashData } from "./mirror.js";
import { childCollections, isBridgeCollection, type Source, type SourceDoc } from "./backfill.js";
import { flyerbaseInventory } from "./inventory.js";
import { gather, pool } from "./pool.js";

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

/** The difference between the hash of a source document and that of Flyerbase's, if any. */
function diff(source: string | undefined, target: string | undefined): DiffKind | undefined {
  if (source === target) return undefined;
  if (source === undefined) return "missing_in_firestore";
  return target === undefined ? "missing_in_flyerbase" : "content_differs";
}

/** The hash of a document that changed too recently to be compared. */
const tooRecent = "";

/** Ids with the hashes of their documents, and where the next page starts if there is one. */
interface Page {
  docs: [string, string][];
  next?: string;
}

/** One side of a collection, read page by page in the order of the ids. */
class Side {
  /** The documents that the other side has not shown yet: id to hash. */
  readonly waiting = new Map<string, string>();
  /** The last id read. */
  last = "";
  done = false;
  private coming!: Promise<Page>;

  constructor(private readonly page: (from: string | undefined) => Promise<Page>) {
    this.fetch(undefined);
  }

  private fetch(from: string | undefined): void {
    this.coming = this.page(from);
    this.coming.catch(() => {}); // next() throws it, if anybody still asks
  }

  /** The next page. The one after it is on its way by then. */
  async next(): Promise<[string, string][]> {
    const { docs, next } = await this.coming;
    if (next === undefined) this.done = true;
    else {
      this.last = docs[docs.length - 1][0];
      this.fetch(next);
    }
    return docs;
  }
}

/**
 * Reads two sides beside each other and calls each for every id with what they
 * have, once both have shown it, or at the end. Both sides list their ids in
 * nearly the same order, and the one that is behind is read next, so few wait. If
 * the orders differ more wait, and the result is the same.
 */
async function sideBySide(source: Side, target: Side, each: (id: string, source: string | undefined, target: string | undefined) => void): Promise<void> {
  while (!source.done || !target.done) {
    const [side, other] = target.done || (!source.done && source.last <= target.last) ? [source, target] : [target, source];
    for (const [id, hash] of await side.next()) {
      const there = other.waiting.get(id);
      if (there === undefined) {
        side.waiting.set(id, hash);
        continue;
      }
      other.waiting.delete(id);
      if (side === source) each(id, hash, there);
      else each(id, there, hash);
    }
  }
  for (const [id, hash] of source.waiting) each(id, hash, undefined);
  for (const [id, hash] of target.waiting) each(id, undefined, hash);
}

/**
 * parity compares every document of the chosen collections by id and content.
 * Both sides are read beside each other, page by page, and only the documents that
 * the other side has not shown yet are kept, so memory doesn't grow with the
 * collection but for the ids whose subcollections are to be listed, and for the
 * differences. Paths that differ are read again on both sides after the lag
 * window, and only those still differing are reported.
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
  const targetPage = Math.min(pageSize, 1000);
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
    const held: string[] = []; // the ids on Flyerbase, for their subcollections
    const flyerbase = new Side(async (from) => {
      const page = await flyerbaseHashes(opts.db, coll, from, targetPage, opts.minVersion);
      c.flyerbase += page.docs.length;
      if (sub) for (const [id] of page.docs) held.push(id);
      return page;
    });
    const firestore = new Side(async (after) => {
      const cutoff = cutoffNow();
      const read = await opts.source.page(coll, after, pageSize);
      c.firestore += read.length;
      const docs = read.map((d): [string, string] => [d.path.slice(coll.length + 1), millis(d.updateTime) > cutoff ? tooRecent : sourceHash(d)]);
      return { docs, next: read.length < pageSize ? undefined : docs[docs.length - 1][0] };
    });
    await sideBySide(firestore, flyerbase, (id, a, b) => {
      if (a === tooRecent) {
        c.skipped++;
        return;
      }
      const k = diff(a, b);
      if (k) candidates.push({ path: `${coll}/${id}`, kind: k });
      else c.matched++;
    });
    if (sub) {
      const children = await both(
        coll,
        () => childCollections(opts.source, coll, concurrency),
        async () => {
          for (const id of await target.missing(coll)) held.push(id);
          return gather(held, concurrency, (id) => target.collections(`${coll}/${id}`));
        },
      );
      for (const ch of children.reverse()) stack.push(ch);
    }
  }

  // The confirm pass: a write the bridge had not applied yet, or a delete,
  // looks like a difference in the scan. Read each candidate again once the
  // lag window has passed.
  if (candidates.length > 0 && lagMs > 0) await sleep(lagMs);
  const confirmed: { i: number; d: Difference }[] = [];
  await pool(candidates, concurrency, async (cand, i) => {
    const coll = cand.path.slice(0, cand.path.lastIndexOf("/"));
    const c = counts[coll];
    const src = await opts.source.get(cand.path);
    if (src && millis(src.updateTime) > cutoffNow()) {
      c.skipped++;
      return;
    }
    const snap = await opts.db.doc(cand.path).get({ minVersion: opts.minVersion, source: "server" });
    if (!src && !snap.exists) return; // deleted on both sides since the scan
    const k = diff(src && sourceHash(src), snap.exists ? hashData(snap.data()) : undefined);
    if (!k) {
      c.matched++;
      return;
    }
    c[k]++;
    confirmed.push({ i, d: { path: cand.path, kind: k } });
  });
  const total = confirmed.length;
  const differences = confirmed.sort((a, b) => a.i - b.i).slice(0, maxPaths).map((x) => x.d);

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

/** A page of a Flyerbase collection from a cursor on, with the documents' hashes. */
async function flyerbaseHashes(db: Flyerbase, coll: string, from: string | undefined, limit: number, minVersion?: number): Promise<Page> {
  const q = db.collection(coll).limit(limit);
  const snap = await (from === undefined ? q : q.startAfter(from)).get({ minVersion });
  return { docs: snap.docs.map((d) => [d.id, hashData(d.data())]), next: snap.size < limit ? undefined : snap.nextCursor };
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
