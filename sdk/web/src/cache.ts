// Local caches for the web SDK: what the client last saw of each document
// and each query, for reads while offline. See README.md#offline.

import type { Data } from "./index.js";

/** A document as last seen: data is undefined when it does not exist. */
import type { Transform } from "./field-values.js";

export interface CachedDoc {
  path: string;
  data?: Data;
  /** The type map of data (ADR-0016), when it has values that are not plain JSON. */
  types?: Record<string, string>;
  /** The log sequence of the change this state came from. */
  version: number;
}

/** The documents a query returned, by path, and when. */
export interface CachedQuery {
  paths: string[];
  readAt: number;
}

/** A write made while the server was out of reach, waiting to be sent. */
export interface PendingWrite {
  /** Set by the cache: the order writes are sent in. */
  seq?: number;
  op: "create" | "set" | "update" | "merge" | "delete";
  path: string;
  /** The data. Of an update or a merge, by field path, with undefined for a field to remove. */
  data?: Data;
  /** The type map of data (ADR-0016), when it has values that are not plain JSON. */
  types?: Record<string, string>;
  /** What the write does to fields by what they hold at the commit, such as counting. */
  transforms?: Transform[];
  /**
   * The If-Match precondition: the version the write was based on (0: the
   * document must not exist), or "previous" for the version the previous
   * pending write to the same path produces. Undefined sends none.
   */
  ifVersion?: number | "previous";
  /**
   * The write's idempotency key, sent as Idempotency-Key. Every attempt
   * sends the same one, so a write whose first attempt did commit (its
   * answer lost on the way) is not applied again. The server remembers keys
   * for two minutes.
   */
  key?: string;
}

/**
 * Where the client keeps documents and query results. putDocs keeps, for
 * each path, the state with the highest version, so an older response that
 * arrives late never overwrites a newer one.
 */
export interface Cache {
  getDoc(path: string): Promise<CachedDoc | undefined>;
  putDocs(docs: CachedDoc[]): Promise<void>;
  getQuery(key: string): Promise<CachedQuery | undefined>;
  putQuery(key: string, q: CachedQuery): Promise<void>;
  /** Appends a write to the queue and returns it with its seq. */
  addPending(w: PendingWrite): Promise<PendingWrite>;
  /** The queued writes, oldest first. */
  pending(): Promise<PendingWrite[]>;
  removePending(seq: number): Promise<void>;
  /** Removes everything, including writes not yet sent. */
  clear(): Promise<void>;
}

/** A cache in memory: survives going offline, not a page reload. */
export function memoryCache(): Cache {
  const docs = new Map<string, CachedDoc>();
  const queries = new Map<string, CachedQuery>();
  const queue = new Map<number, PendingWrite>();
  let seq = 0;
  return {
    async getDoc(path) {
      const d = docs.get(path);
      return d && structuredClone(d);
    },
    async putDocs(ds) {
      for (const d of ds) {
        const cur = docs.get(d.path);
        if (!cur || d.version >= cur.version) docs.set(d.path, structuredClone(d));
      }
    },
    async getQuery(key) {
      const q = queries.get(key);
      return q && structuredClone(q);
    },
    async putQuery(key, q) {
      const cur = queries.get(key);
      if (!cur || q.readAt >= cur.readAt) queries.set(key, structuredClone(q));
    },
    async addPending(w) {
      const out = { ...structuredClone(w), seq: ++seq };
      queue.set(out.seq, out);
      return structuredClone(out);
    },
    async pending() {
      return [...queue.values()].sort((a, b) => a.seq! - b.seq!).map((w) => structuredClone(w));
    },
    async removePending(n) {
      queue.delete(n);
    },
    async clear() {
      docs.clear();
      queries.clear();
      queue.clear();
    },
  };
}

/**
 * A cache in IndexedDB, so offline reads survive a reload. name is the
 * database name; use one per signed-in user, and clear() it on sign-out.
 */
export function indexedDBCache(name = "flyerbase", idb: IDBFactory = globalThis.indexedDB): Cache {
  let opened: Promise<IDBDatabase> | undefined;
  const db = () =>
    (opened ??= new Promise((resolve, reject) => {
      const req = idb.open(name, 2);
      req.onupgradeneeded = (ev) => {
        if (ev.oldVersion < 1) {
          req.result.createObjectStore("docs", { keyPath: "path" });
          req.result.createObjectStore("queries", { keyPath: "key" });
        }
        if (ev.oldVersion < 2) req.result.createObjectStore("pending", { keyPath: "seq", autoIncrement: true });
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    }));
  const tx = async <T>(
    stores: string[],
    mode: IDBTransactionMode,
    fn: (t: IDBTransaction) => Promise<T> | T,
  ): Promise<T> => {
    const t = (await db()).transaction(stores, mode);
    const done = new Promise<void>((resolve, reject) => {
      t.oncomplete = () => resolve();
      t.onerror = () => reject(t.error);
      t.onabort = () => reject(t.error);
    });
    const out = await fn(t);
    await done;
    return out;
  };
  const req = <T>(r: IDBRequest<T>) =>
    new Promise<T>((resolve, reject) => {
      r.onsuccess = () => resolve(r.result);
      r.onerror = () => reject(r.error);
    });
  return {
    getDoc: (path) => tx(["docs"], "readonly", (t) => req<CachedDoc | undefined>(t.objectStore("docs").get(path))),
    putDocs: (ds) =>
      tx(["docs"], "readwrite", async (t) => {
        const s = t.objectStore("docs");
        await Promise.all(
          ds.map(async (d) => {
            const cur = await req<CachedDoc | undefined>(s.get(d.path));
            if (!cur || d.version >= cur.version) await req(s.put(d));
          }),
        );
      }),
    getQuery: async (key) => {
      const row = await tx(["queries"], "readonly", (t) =>
        req<(CachedQuery & { key: string }) | undefined>(t.objectStore("queries").get(key)),
      );
      return row && { paths: row.paths, readAt: row.readAt };
    },
    putQuery: (key, q) =>
      tx(["queries"], "readwrite", async (t) => {
        const s = t.objectStore("queries");
        const cur = await req<CachedQuery | undefined>(s.get(key));
        if (!cur || q.readAt >= cur.readAt) await req(s.put({ key, ...q }));
      }),
    addPending: (w) =>
      tx(["pending"], "readwrite", async (t) => {
        const { seq: _, ...rest } = w;
        const key = await req(t.objectStore("pending").add(rest));
        return { ...rest, seq: Number(key) };
      }),
    pending: () => tx(["pending"], "readonly", (t) => req<PendingWrite[]>(t.objectStore("pending").getAll())),
    removePending: (n) =>
      tx(["pending"], "readwrite", async (t) => {
        await req(t.objectStore("pending").delete(n));
      }),
    clear: () =>
      tx(["docs", "queries", "pending"], "readwrite", async (t) => {
        await req(t.objectStore("docs").clear());
        await req(t.objectStore("queries").clear());
        await req(t.objectStore("pending").clear());
      }),
  };
}
