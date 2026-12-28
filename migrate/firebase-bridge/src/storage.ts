// The forward bridge for Cloud Storage: mirrors uploads and deletes of a
// Firebase bucket into a Flyerbase bucket through the Storage API
// (docs/storage.md), so every mirrored object has its object.v1.* event.
//
// Objects are not merged like documents, so the bridge does not apply the
// change an event describes. It reconciles: on any event for a name it reads
// the object's current state in Cloud Storage and makes Flyerbase match.
// Events that arrive twice or out of order then all converge on the latest
// state, and the ledger (_mirror/{hash("objects/{bucket}/{name}")}) records
// the generation mirrored, so a redelivery is a duplicate.
// Structural types only, so this file needs no Firebase SDK.

import { FlyerbaseError, Transaction, type Data, type Flyerbase } from "@flyerbase/web";
import { ledgerPath, normTime, type LedgerEntry } from "./mirror.js";

/** An object's metadata, as Cloud Storage reports it. */
export interface GcsMetadata {
  name?: string;
  generation?: string | number;
  /** Last update, RFC 3339. */
  updated?: string;
  contentType?: string;
}

/** One object in a bucket, as firebase-admin's Storage bucket.file(name) gives it. */
export interface GcsFile {
  getMetadata(): Promise<[GcsMetadata, ...unknown[]]>;
  download(): Promise<[Buffer, ...unknown[]]>;
}

/** A bucket, as firebase-admin's getStorage().bucket(name) gives it. */
export interface GcsBucket {
  file(name: string): GcsFile;
}

/** Calls the Storage API as the bridge workload. */
export class StorageClient {
  constructor(private readonly opts: { url: string; token: () => Promise<string> | string; fetch?: typeof fetch }) {}

  private async call(method: string, bucket: string, name: string, body?: Buffer, contentType?: string): Promise<Response> {
    const f = this.opts.fetch ?? fetch;
    const path = name.split("/").map(encodeURIComponent).join("/");
    const headers: Record<string, string> = { authorization: `Bearer ${await this.opts.token()}` };
    if (body) headers["content-type"] = contentType || "application/octet-stream";
    return f(`${this.opts.url.replace(/\/$/, "")}/v1/buckets/${encodeURIComponent(bucket)}/objects/${path}`, {
      method,
      headers,
      body: body ? new Uint8Array(body) : undefined,
    });
  }

  /** Uploads bytes. */
  async put(bucket: string, name: string, body: Buffer, contentType?: string): Promise<void> {
    const res = await this.call("PUT", bucket, name, body, contentType);
    if (!res.ok) throw new FlyerbaseError(res.status, `storage put ${name}: ${await res.text()}`);
  }

  /** Deletes; true if there was an object. */
  async delete(bucket: string, name: string): Promise<boolean> {
    const res = await this.call("DELETE", bucket, name);
    if (res.status === 404) return false;
    if (!res.ok) throw new FlyerbaseError(res.status, `storage delete ${name}: ${await res.text()}`);
    return true;
  }
}

/** What sync did. */
export type StorageOutcome = "uploaded" | "deleted" | "duplicate";

export interface StorageMirrorOptions {
  /** The bridge's Flyerbase client, for the ledger. */
  db: Flyerbase;
  storage: StorageClient;
  /** The Firebase bucket to read. */
  source: GcsBucket;
  /** The Flyerbase bucket to write, e.g. "uploads". */
  bucket: string;
  /** Maps a Firebase object name to a Flyerbase one; default the same name. */
  rename?: (name: string) => string;
}

/** The ledger entry of an object: hash holds the generation mirrored. */
export function objectLedgerPath(bucket: string, name: string): string {
  return ledgerPath(`objects/${bucket}/${name}`);
}

const notFound = (e: unknown) => {
  const o = e as { code?: unknown; status?: unknown };
  return o?.code === 404 || o?.status === 404 || o?.code === "404";
};

/** StorageMirror makes a Flyerbase bucket match a Firebase bucket, object by object. */
export class StorageMirror {
  constructor(private readonly opts: StorageMirrorOptions) {}

  /**
   * sync mirrors the current state of one object. origin is recorded in the
   * ledger, e.g. the trigger's event type.
   */
  async sync(name: string, origin: string): Promise<StorageOutcome> {
    return this.syncOnce(name, origin, false);
  }

  private async syncOnce(name: string, origin: string, force: boolean): Promise<StorageOutcome> {
    for (let attempt = 1; ; attempt++) {
      try {
        return await this.syncTry(name, origin, force);
      } catch (e) {
        // A duplicate rested on a ledger read that a newer write has
        // passed: decide again on the newer state.
        if (!(e instanceof FlyerbaseError) || !e.conflict || attempt >= 10) throw e;
        await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
      }
    }
  }

  private async syncTry(name: string, origin: string, force: boolean): Promise<StorageOutcome> {
    const { db, storage, source, bucket } = this.opts;
    const target = this.opts.rename ? this.opts.rename(name) : name;
    const lref = db.doc(objectLedgerPath(bucket, target));
    const file = source.file(name);
    let meta: GcsMetadata | undefined;
    try {
      [meta] = await file.getMetadata();
    } catch (e) {
      if (!notFound(e)) throw e;
    }
    // The ledger read may lag the log, so a duplicate is checked against
    // it: a newer upload or delete would otherwise hide that the mirrored
    // state is out of date.
    const tx = new Transaction(db);
    const held = (await tx.get(lref)).data() as LedgerEntry | undefined;
    if (meta) {
      const gen = `gcs:${meta.generation ?? meta.updated}`;
      if (!force && held && !held.deleted && held.hash === gen) {
        await tx.check();
        return "duplicate";
      }
      let body: Buffer;
      try {
        [body] = await file.download();
      } catch (e) {
        // Deleted since the metadata was read: its delete event follows.
        if (notFound(e)) return "duplicate";
        throw e;
      }
      await storage.put(bucket, target, body, meta.contentType);
      const kept = await this.record(lref, { path: `objects/${bucket}/${target}`, time: normTime(meta.updated ?? new Date()), origin, hash: gen, deleted: false });
      // A newer state was mirrored while this upload ran, and this upload
      // may have landed after it: mirror the current state once more.
      if (!kept && !force) return this.syncTry(name, origin, true);
      return "uploaded";
    }
    if (!force && held?.deleted) {
      await tx.check();
      return "duplicate";
    }
    const had = await storage.delete(bucket, target);
    const kept = await this.record(lref, { path: `objects/${bucket}/${target}`, time: normTime(new Date()), origin, hash: "", deleted: true });
    if (!kept && !force) return this.syncTry(name, origin, true);
    return had ? "deleted" : "duplicate";
  }

  /**
   * record writes the ledger entry unless a newer one landed meanwhile; false
   * then. A read may lag the entry that the last sync wrote. runTransaction
   * reads at least the version that a try lost to, and waits between tries.
   */
  private record(lref: ReturnType<Flyerbase["doc"]>, entry: LedgerEntry): Promise<boolean> {
    return this.opts.db.runTransaction(
      async (tx) => {
        const cur = (await tx.get(lref)).data() as LedgerEntry | undefined;
        if (cur && cur.time > entry.time) return false;
        tx.set(lref, entry as unknown as Data);
        return true;
      },
      { maxAttempts: 10 },
    );
  }
}
