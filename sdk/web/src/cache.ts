// Local caches for the web SDK: what the client last saw of each document
// and each query, for reads while offline. See README.md#offline.

import type { Data } from "./index.js";

/** A document as last seen: data is undefined when it does not exist. */
export interface CachedDoc {
  path: string;
  data?: Data;
  /** The log sequence of the change this state came from. */
  version: number;
}

/** The documents a query returned, by path, and when. */
export interface CachedQuery {
  paths: string[];
  readAt: number;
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
  clear(): Promise<void>;
}

/** A cache in memory: survives going offline, not a page reload. */
export function memoryCache(): Cache {
  const docs = new Map<string, CachedDoc>();
  const queries = new Map<string, CachedQuery>();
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
    async clear() {
      docs.clear();
      queries.clear();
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
      const req = idb.open(name, 1);
      req.onupgradeneeded = () => {
        req.result.createObjectStore("docs", { keyPath: "path" });
        req.result.createObjectStore("queries", { keyPath: "key" });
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
    clear: () =>
      tx(["docs", "queries"], "readwrite", async (t) => {
        await req(t.objectStore("docs").clear());
        await req(t.objectStore("queries").clear());
      }),
  };
}
