// The backfill: copies existing Firestore documents into Flyerbase through
// the same mirror rule as the forward bridge, so the two can run at once and
// the newest write always wins (docs/migrating-from-firebase.md, "3. Mirror").

import type { Data } from "@flyerbase/web";
import { toFlyerbase, timestampString, type TimestampLike } from "./firestore.js";
import type { Mirror, MirrorOutcome } from "./mirror.js";

/** One source document. */
export interface SourceDoc {
  /** Full path, e.g. posts/p1 or posts/p1/comments/c1. */
  path: string;
  data: Record<string, unknown>;
  /** Last commit time of the document. */
  updateTime: TimestampLike | string;
}

/** Where the backfill reads from: Firestore, or a fake in tests. */
export interface Source {
  /** Collection paths under parent (a document path), or the root collections without one. */
  collections(parent?: string): Promise<string[]>;
  /**
   * The ids of every document of collection, with those of missing documents
   * that still have subcollections: Firestore keeps a document's
   * subcollections when the document is deleted, or was never written.
   */
  ids(collection: string): Promise<string[]>;
  /** Up to limit documents of collection, in document id order, after afterId. */
  page(collection: string, afterId: string | undefined, limit: number): Promise<SourceDoc[]>;
}

/** Progress of a backfill, stored at _mirror_backfill/{name} so a restart resumes. */
export interface Cursor {
  /** Collections finished, in the order they were walked. */
  done: string[];
  /** The collection in progress and the last document id applied in it. */
  collection?: string;
  lastId?: string;
  counts: Record<MirrorOutcome, number>;
}

export interface BackfillOptions {
  source: Source;
  mirror: Mirror;
  /** Names the run; its cursor is _mirror_backfill/{name}. */
  name: string;
  /** Collections to copy; default every root collection. */
  collections?: string[];
  /** Also walk each document's subcollections. Default true. */
  subcollections?: boolean;
  /** Documents per page. Default 300. */
  pageSize?: number;
  /** Applies in flight. Default 8. */
  concurrency?: number;
  /** At most this many applies a second; 0 for no limit. Default 0. */
  ratePerSecond?: number;
  /** Called after each page. */
  onProgress?: (c: Cursor & { page: number }) => void;
}

export const backfillCollection = "_mirror_backfill";
export const backfillOrigin = "backfill";

const zero = (): Record<MirrorOutcome, number> => ({ applied: 0, duplicate: 0, conflict: 0, echo: 0 });

/** A token bucket: wait() resolves when the next apply may start. */
class Limiter {
  private next = 0;
  constructor(private readonly perSecond: number) {}
  async wait(): Promise<void> {
    if (this.perSecond <= 0) return;
    const now = Date.now();
    const at = Math.max(now, this.next);
    this.next = at + 1000 / this.perSecond;
    if (at > now) await new Promise((r) => setTimeout(r, at - now));
  }
}

/**
 * The collections the bridge keeps for itself, on either side: the ledger,
 * manifests, conflicts and job state. They are not data to copy or compare.
 */
export function isBridgeCollection(path: string): boolean {
  return /^_mirror(_[^/]*)?$/.test(path);
}

/**
 * The subcollections of every document of coll, those of missing documents
 * included, in the order of the ids.
 */
export async function childCollections(src: Source, coll: string, concurrency: number): Promise<string[]> {
  const ids = await src.ids(coll);
  const found: string[][] = [];
  await pool([...ids.keys()], concurrency, async (i) => {
    found[i] = await src.collections(`${coll}/${ids[i]}`);
  });
  return found.flat();
}

/**
 * backfill copies every document of the chosen collections, depth first,
 * resuming from its cursor. Each page is applied, then the cursor is saved,
 * so a crash repeats at most one page, which the rule turns into duplicates.
 * It returns the final cursor.
 */
export async function backfill(opts: BackfillOptions): Promise<Cursor> {
  const db = opts.mirror.db;
  const cref = db.doc(`${backfillCollection}/${opts.name}`);
  const pageSize = opts.pageSize ?? 300;
  const concurrency = Math.max(1, opts.concurrency ?? 8);
  const sub = opts.subcollections ?? true;
  const limiter = new Limiter(opts.ratePerSecond ?? 0);
  const snap = await cref.get();
  const cur: Cursor = (snap.data() as unknown as Cursor | undefined) ?? { done: [], counts: zero() };
  cur.counts = { ...zero(), ...cur.counts };
  let pages = 0;
  const save = () => cref.set(cur as unknown as Data);

  const roots = opts.collections ?? (await opts.source.collections()).filter((c) => !isBridgeCollection(c));
  // A stack of collections still to walk; subcollections go on top so the
  // walk is depth first and the cursor stays one collection plus a list.
  // They are listed once a collection's own documents are done, and again
  // after a restart, so nothing about them needs saving.
  const stack = [...roots].reverse();
  const finished = new Set(cur.done);
  while (stack.length > 0) {
    const coll = stack.pop()!;
    if (!finished.has(coll)) {
      let after = cur.collection === coll ? cur.lastId : undefined;
      for (;;) {
        const docs = await opts.source.page(coll, after, pageSize);
        if (docs.length === 0) break;
        await pool(docs, concurrency, async (d) => {
          await limiter.wait();
          const { outcome } = await opts.mirror.apply({
            path: d.path,
            data: toFlyerbase(d.data) as Data,
            time: typeof d.updateTime === "string" ? d.updateTime : timestampString(d.updateTime),
            origin: backfillOrigin,
          });
          cur.counts[outcome]++;
        });
        after = docs[docs.length - 1].path.slice(coll.length + 1);
        cur.collection = coll;
        cur.lastId = after;
        await save();
        pages++;
        opts.onProgress?.({ ...cur, page: pages });
        if (docs.length < pageSize) break;
      }
      cur.done.push(coll);
      finished.add(coll);
      cur.collection = undefined;
      cur.lastId = undefined;
      await save();
    }
    if (sub) for (const c of (await childCollections(opts.source, coll, concurrency)).reverse()) stack.push(c);
  }
  return cur;
}

/** Runs fn over items with at most n in flight; the first error stops it. */
export async function pool<T>(items: T[], n: number, fn: (t: T) => Promise<void>): Promise<void> {
  let i = 0;
  const worker = async () => {
    while (i < items.length) await fn(items[i++]);
  };
  await Promise.all(Array.from({ length: Math.min(n, items.length) }, worker));
}

/** A firebase-admin Query, as far as the source uses it. */
export interface QueryLike {
  startAfter(id: string): QueryLike;
  limit(n: number): QueryLike;
  get(): Promise<{ docs: { ref: { path: string }; data(): Record<string, unknown>; updateTime: TimestampLike }[] }>;
}

/** The parts of firebase-admin's Firestore the source uses. */
export interface FirestoreLike {
  listCollections(): Promise<{ path: string }[]>;
  doc(path: string): {
    listCollections(): Promise<{ path: string }[]>;
    get(): Promise<{ exists: boolean; data(): Record<string, unknown> | undefined; updateTime?: TimestampLike }>;
  };
  collection(path: string): { orderBy(field: never): QueryLike; listDocuments(): Promise<{ id: string }[]> };
}

/**
 * firestoreSource reads with firebase-admin. documentId is
 * FieldPath.documentId() from firebase-admin/firestore, passed in so this
 * module needs no Firebase import.
 */
export function firestoreSource(fs: FirestoreLike, documentId: unknown): Source & { get(path: string): Promise<SourceDoc | undefined> } {
  return {
    async get(path) {
      const d = await fs.doc(path).get();
      if (!d.exists || !d.updateTime) return undefined;
      return { path, data: d.data() ?? {}, updateTime: d.updateTime };
    },
    async collections(parent) {
      const cs = parent ? await fs.doc(parent).listCollections() : await fs.listCollections();
      return cs.map((c) => c.path).sort();
    },
    async ids(collection) {
      return (await fs.collection(collection).listDocuments()).map((d) => d.id);
    },
    async page(collection, afterId, limit) {
      let q = fs.collection(collection).orderBy(documentId as never);
      if (afterId !== undefined) q = q.startAfter(afterId);
      const res = await q.limit(limit).get();
      return res.docs.map((d) => ({ path: d.ref.path, data: d.data(), updateTime: d.updateTime }));
    },
  };
}
