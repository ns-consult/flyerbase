// Firebase Storage download URLs stored in documents, and their rewrite to
// Flyerbase object references (docs/migrating-from-firebase.md, stage 8).
//
// A Firebase download URL keeps working only while the old bucket exists.
// Run the rewrite once the reverse bridge is off: before that, the reverse
// bridge would copy the new references back to Firestore, where old app
// builds cannot open them. Until then, resolve URLs at read time with
// parseStorageURL in the seam.

import { FlyerbaseError, type Data, type Flyerbase } from "@flyerbase/web";

/** A Cloud Storage object named by a URL. */
export interface StorageRef {
  bucket: string;
  name: string;
}

/**
 * parseStorageURL recognizes the forms Firebase apps store:
 *
 *   https://firebasestorage.googleapis.com/v0/b/{bucket}/o/{name}?alt=media&token=...
 *   https://storage.googleapis.com/{bucket}/{name}
 *   gs://{bucket}/{name}
 *
 * In the first form the name is one URL-encoded segment. It returns
 * undefined for anything else.
 */
export function parseStorageURL(s: string): StorageRef | undefined {
  if (s.startsWith("gs://")) {
    const rest = s.slice(5);
    const i = rest.indexOf("/");
    if (i <= 0 || i === rest.length - 1) return undefined;
    return { bucket: rest.slice(0, i), name: rest.slice(i + 1) };
  }
  if (!s.startsWith("https://")) return undefined;
  let u: URL;
  try {
    u = new URL(s);
  } catch {
    return undefined;
  }
  try {
    if (u.hostname === "firebasestorage.googleapis.com") {
      const m = /^\/v0\/b\/([^/]+)\/o\/([^/]+)$/.exec(u.pathname);
      if (!m) return undefined;
      return { bucket: decodeURIComponent(m[1]), name: decodeURIComponent(m[2]) };
    }
    if (u.hostname === "storage.googleapis.com") {
      const m = /^\/([^/]+)\/(.+)$/.exec(u.pathname);
      if (!m) return undefined;
      return { bucket: decodeURIComponent(m[1]), name: m[2].split("/").map(decodeURIComponent).join("/") };
    }
  } catch {
    return undefined; // a malformed escape
  }
  return undefined;
}

/** The default reference: the Storage API path, which apps turn into a signed URL. */
export function storageAPIPath(bucket: string, name: string): string {
  return `/v1/buckets/${encodeURIComponent(bucket)}/objects/${name.split("/").map(encodeURIComponent).join("/")}`;
}

export interface RewriteOptions {
  /** Firebase bucket to Flyerbase bucket; URLs of other buckets are left alone. */
  buckets: Record<string, string>;
  /** Maps a Flyerbase bucket and object name to the stored value. Default storageAPIPath. */
  to?: (bucket: string, name: string) => string;
  /** Maps the object name, as the bridge's rename did. Default the same name. */
  rename?: (name: string) => string;
}

/** One replaced value. */
export interface Rewrite {
  /** Dotted field path, with array indexes, e.g. photos.0.url. */
  field: string;
  from: string;
  to: string;
}

/**
 * rewriteURLs returns a copy of data with every Firebase Storage URL of a
 * mapped bucket replaced, at any depth, and the list of replacements.
 */
export function rewriteURLs(data: Data, opts: RewriteOptions): { data: Data; rewrites: Rewrite[] } {
  const to = opts.to ?? storageAPIPath;
  const rewrites: Rewrite[] = [];
  const walk = (v: unknown, field: string): unknown => {
    if (typeof v === "string") {
      const ref = parseStorageURL(v);
      const target = ref && opts.buckets[ref.bucket];
      if (!ref || target === undefined) return v;
      const out = to(target, opts.rename ? opts.rename(ref.name) : ref.name);
      rewrites.push({ field, from: v, to: out });
      return out;
    }
    if (Array.isArray(v)) return v.map((x, i) => walk(x, field ? `${field}.${i}` : String(i)));
    // A time, a place or a reference is no map: it stays as it is.
    if (v !== null && typeof v === "object" && [Object.prototype, null].includes(Object.getPrototypeOf(v))) {
      const o: Record<string, unknown> = {};
      for (const [k, x] of Object.entries(v)) o[k] = walk(x, field ? `${field}.${k}` : k);
      return o;
    }
    return v;
  };
  return { data: walk(data, "") as Data, rewrites };
}

export interface RewriteCollectionOptions extends RewriteOptions {
  db: Flyerbase;
  collection: string;
  /** Report only. Default false. */
  dryRun?: boolean;
  /** Documents per page, at most 1000. Default 300. */
  pageSize?: number;
  /** Called for each document that has rewrites. */
  onDocument?: (path: string, rewrites: Rewrite[], outcome: "rewritten" | "would_rewrite" | "changed") => void;
}

export interface RewriteReport {
  scanned: number;
  rewritten: number;
  /** Rewrites found in a dry run. */
  wouldRewrite: number;
  /** Documents that changed between the read and the write; run again. */
  changed: number;
  fields: number;
}

/**
 * rewriteCollection rewrites the URLs in every document of one Flyerbase
 * collection. Each write carries the version read (ifVersion), so a
 * document written meanwhile is left alone and counted as changed; a
 * second run picks it up. Subcollections are separate collections.
 */
export async function rewriteCollection(opts: RewriteCollectionOptions): Promise<RewriteReport> {
  const { db } = opts;
  const limit = Math.min(Math.max(opts.pageSize ?? 300, 1), 1000);
  const rep: RewriteReport = { scanned: 0, rewritten: 0, wouldRewrite: 0, changed: 0, fields: 0 };
  let q = db.collection(opts.collection).limit(limit);
  for (;;) {
    const snap = await q.get();
    for (const d of snap.docs) {
      rep.scanned++;
      // As the Data API holds them, and back with the same types: times, bytes
      // and the difference between 7.0 and 7 stay.
      const { data, rewrites } = rewriteURLs(d.raw() ?? {}, opts);
      if (rewrites.length === 0) continue;
      rep.fields += rewrites.length;
      if (opts.dryRun) {
        rep.wouldRewrite++;
        opts.onDocument?.(d.path, rewrites, "would_rewrite");
        continue;
      }
      try {
        await db.request("POST", "/v1/batch", { writes: [{ op: "set", path: d.path, data, types: d.types, ifVersion: d.version }] });
        rep.rewritten++;
        opts.onDocument?.(d.path, rewrites, "rewritten");
      } catch (e) {
        if (!(e instanceof FlyerbaseError) || !e.conflict) throw e;
        rep.changed++;
        opts.onDocument?.(d.path, rewrites, "changed");
      }
    }
    if (!snap.nextCursor || snap.size < limit) return rep;
    q = db.collection(opts.collection).limit(limit).startAfter(snap.nextCursor);
  }
}
