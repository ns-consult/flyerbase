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

import { createHash } from "node:crypto";
import { FlyerbaseError, type Data, type Flyerbase } from "@flyerbase/web";
import { canonicalJSON, ledgerPath, normTime, readCurrent, type LedgerEntry } from "./mirror.js";

/** An object's metadata, as Cloud Storage reports it. */
export interface GcsMetadata {
  bucket?: string;
  name?: string;
  generation?: string | number;
  /** Last update, RFC 3339. */
  updated?: string;
  contentType?: string;
  /** Counts the metadata edits of this generation. */
  metageneration?: string | number;
  size?: string | number;
  /** Base64; missing for composite objects. */
  md5Hash?: string;
  contentEncoding?: string;
  /** The app's own metadata, and Firebase's download tokens. */
  metadata?: Record<string, unknown>;
}

/** One object in a bucket, as firebase-admin's Storage bucket.file(name) gives it. */
export interface GcsFile {
  getMetadata(): Promise<[GcsMetadata, ...unknown[]]>;
  download(): Promise<[Buffer, ...unknown[]]>;
}

/** A bucket, as firebase-admin's getStorage().bucket(name) gives it. */
export interface GcsBucket {
  /** With a generation, only that one: reading it fails once it has been replaced. */
  file(name: string, opts?: { generation?: string | number }): GcsFile;
}

/** Base64 of the MD5, as both stores report it. */
export function md5(body: Buffer): string {
  return createHash("md5").update(body).digest("base64");
}

/** An object in a listing of the Storage API. */
export interface StoredObject {
  name: string;
  size: number;
  contentType: string;
}

/**
 * Whether a name ends with a slash: what the Firebase console makes for an empty
 * folder. Flyerbase has no folders of their own.
 */
export const isFolderMarker = (name: string) => name.endsWith("/");

/**
 * Cloud Storage takes names with a part that is empty, "." or "..". In a URL they
 * mean another object ("a/../b" is "b"), so the Storage API must not be asked for them.
 */
function checkName(name: string): void {
  if (name.split("/").some((p) => p === "" || p === "." || p === "..")) {
    throw new FlyerbaseError(400, `storage: Flyerbase can't have an object named ${JSON.stringify(name)}: a part of it is empty, "." or ".."`);
  }
}

/** Calls the Storage API as the bridge workload. */
export class StorageClient {
  constructor(private readonly opts: { url: string; token: () => Promise<string> | string; fetch?: typeof fetch }) {}

  private async call(method: string, bucket: string, name: string | undefined, body?: Buffer, contentType?: string, query = "", onlyNew = false): Promise<Response> {
    const f = this.opts.fetch ?? fetch;
    if (name !== undefined) checkName(name);
    const path = name === undefined ? "" : `/${name.split("/").map(encodeURIComponent).join("/")}`;
    const headers: Record<string, string> = { authorization: `Bearer ${await this.opts.token()}` };
    if (body) headers["content-type"] = contentType || "application/octet-stream";
    if (onlyNew) headers["if-none-match"] = "*";
    return f(`${this.opts.url.replace(/\/$/, "")}/v1/buckets/${encodeURIComponent(bucket)}/objects${path}${query}`, {
      method,
      headers,
      body: body ? new Uint8Array(body) : undefined,
    });
  }

  /** Uploads bytes. It fails if the store reports a hash of other bytes, and with onlyNew if the name is taken. */
  async put(bucket: string, name: string, body: Buffer, contentType?: string, onlyNew = false): Promise<void> {
    const res = await this.call("PUT", bucket, name, body, contentType, "", onlyNew);
    if (!res.ok) throw new FlyerbaseError(res.status, `storage put ${name}: ${await res.text()}`);
    const { md5Hash } = (await res.json()) as { md5Hash?: string };
    if (md5Hash && md5Hash !== md5(body)) throw new Error(`storage put ${name}: the store has other bytes`);
  }

  /** Downloads an object; undefined if there is none. */
  async get(bucket: string, name: string): Promise<{ body: Buffer; contentType: string } | undefined> {
    const bytes = await this.open(bucket, name);
    return bytes && { body: Buffer.from(await bytes.arrayBuffer()), contentType: bytes.headers.get("content-type") ?? "application/octet-stream" };
  }

  /** The object's signed address, which needs no token; undefined if there is none. */
  async signed(bucket: string, name: string): Promise<{ url: string; expiresAt: string } | undefined> {
    const res = await this.call("GET", bucket, name, undefined, undefined, "?alt=url");
    if (res.status === 404) return undefined;
    if (!res.ok) throw new FlyerbaseError(res.status, `storage get ${name}: ${await res.text()}`);
    return (await res.json()) as { url: string; expiresAt: string };
  }

  /** The store's answer with the object, whose body isn't read yet; undefined if there is none. range is a Range header. */
  async open(bucket: string, name: string, range?: string): Promise<Response | undefined> {
    const at = await this.signed(bucket, name);
    if (!at) return undefined;
    const res = await (this.opts.fetch ?? fetch)(at.url, range ? { headers: { range } } : undefined);
    if (res.status === 404) return undefined;
    if (!res.ok) throw new Error(`storage get ${name}: the store answered ${res.status}`);
    return res;
  }

  /** Gives an object another name in its bucket, and with move ends the old one; false if there is no such object. */
  async copy(bucket: string, name: string, to: string, move = false): Promise<boolean> {
    const res = await this.call("POST", bucket, to, undefined, undefined, `?${new URLSearchParams({ copyFrom: name, ...(move ? { move: "true" } : {}) })}`);
    if (res.status === 404) return false;
    if (!res.ok) throw new FlyerbaseError(res.status, `storage copy ${name}: ${await res.text()}`);
    return true;
  }

  /** Lists every object whose name begins with prefix, which may end inside a name. */
  async *withPrefix(bucket: string, prefix: string): AsyncGenerator<StoredObject> {
    for await (const f of this.list(bucket, prefix.slice(0, prefix.lastIndexOf("/") + 1), (folder) => folder.startsWith(prefix))) {
      if (f.name.startsWith(prefix)) yield f;
    }
  }

  /** Lists every object below a folder, "" for the whole bucket, but for those below the folders in it that enter refuses. */
  async *list(bucket: string, folder = "", enter?: (folder: string) => boolean): AsyncGenerator<StoredObject> {
    for (let pageToken: string | undefined; ; ) {
      const q = new URLSearchParams({ folder, pageSize: "1000", ...(pageToken ? { pageToken } : {}) });
      const res = await this.call("GET", bucket, undefined, undefined, undefined, `?${q}`);
      if (!res.ok) throw new FlyerbaseError(res.status, `storage list ${bucket}/${folder}: ${await res.text()}`);
      const page = (await res.json()) as { files: StoredObject[]; folders: string[]; nextPageToken?: string };
      yield* page.files;
      for (const f of page.folders) if (!enter || enter(`${f}/`)) yield* this.list(bucket, f);
      if (!page.nextPageToken) return;
      pageToken = page.nextPageToken;
    }
  }

  /** Deletes; true if there was an object. */
  async delete(bucket: string, name: string): Promise<boolean> {
    const res = await this.call("DELETE", bucket, name);
    if (res.status === 404) return false;
    if (!res.ok) throw new FlyerbaseError(res.status, `storage delete ${name}: ${await res.text()}`);
    return true;
  }
}

/**
 * What sync did. metadata: only the object's record was written, no bytes.
 * echo: the bytes came from Flyerbase (StorageReturn), or Flyerbase owns the name.
 * folder: the name marks an empty folder, which Flyerbase doesn't have.
 */
export type StorageOutcome = "uploaded" | "metadata" | "deleted" | "duplicate" | "echo" | "folder";

/**
 * Custom metadata on an object that was copied back from Flyerbase: the MD5
 * of what was copied. An upload by a Firebase client removes it.
 */
export const returnMark = "flyerbaseReturnMd5";

/** Whether an object's bytes were copied back from Flyerbase. */
export function isReturned(meta: GcsMetadata): boolean {
  return meta.md5Hash !== undefined && meta.metadata?.[returnMark] === meta.md5Hash;
}

/** Which of an object's custom metadata to mirror. */
export interface ObjectMetadataOptions {
  /** The names of the entries, such as "workflow". Nothing else is copied. */
  keys: string[];
  /**
   * Allow names in keys that look like credentials (token, secret, password
   * and the like). Firebase's download tokens are never copied.
   */
  credentials?: boolean;
}

/** Whoever has this one can read the object. */
const downloadTokens = "firebaseStorageDownloadTokens";
const credentialLike = /token|secret|passw|credential|signature|api[-_]?key|private[-_]?key|authorization/i;

/** Throws for names that would copy a credential. */
export function checkMetadataKeys(opts: ObjectMetadataOptions | undefined): void {
  for (const k of opts?.keys ?? []) {
    if (k === downloadTokens) throw new Error(`${downloadTokens} lets anyone read the object, and is not copied`);
    if (credentialLike.test(k) && !opts!.credentials) throw new Error(`metadata ${JSON.stringify(k)} looks like a credential: set credentials to copy it all the same`);
  }
}

/** The selected entries of an object's custom metadata, and the names of the others. */
export function selectMetadata(meta: GcsMetadata, opts: ObjectMetadataOptions | undefined): { metadata: Record<string, string>; omitted: string[] } {
  const keys = new Set(opts?.keys);
  const metadata: Record<string, string> = {};
  const omitted: string[] = [];
  for (const k of Object.keys(meta.metadata ?? {}).sort()) {
    const v = meta.metadata![k];
    if (v === null || v === undefined) continue;
    if (k === returnMark) continue;
    if (keys.has(k)) metadata[k] = String(v);
    else omitted.push(k);
  }
  return { metadata, omitted };
}

export const objectCollection = "_mirror_objects";

/**
 * What a mirrored object was in Cloud Storage, at objectRecordPath. Kept when
 * StorageMirrorOptions.metadata is set, and gone with the object.
 */
export interface ObjectRecord {
  bucket: string;
  name: string;
  /** Where it came from: the bytes' generation and the metadata's revision were read together. */
  source: { bucket: string; name: string; generation: string; metageneration: string; updated: string };
  size: number;
  /** Of the bytes that were uploaded. */
  md5Hash: string;
  /** The type in Cloud Storage now; the object in Flyerbase has that of the upload. */
  contentType: string;
  /** The selected custom metadata. */
  metadata: Record<string, string>;
  /** The names of custom metadata that was not selected, never the values. */
  omitted: string[];
}

/** An object's record, for the Flyerbase bucket and name. */
export function objectRecordPath(bucket: string, name: string): string {
  return `${objectCollection}/${objectLedgerPath(bucket, name).split("/")[1]}`;
}

/** An object's ledger entry: hash is the generation. */
interface ObjectLedger extends LedgerEntry {
  /** With metadata: the revision mirrored, and a hash of what was selected of it. */
  metageneration?: string;
  selected?: string;
}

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
  /**
   * Mirror custom metadata, into a record beside the object (ObjectRecord),
   * and keep it up when only the metadata changes. Needs the trigger
   * metadataUpdated, and the bridge's policy to cover _mirror_objects.
   */
  metadata?: ObjectMetadataOptions;
  /**
   * Which Firebase names Firebase still owns; default all. Return false for a
   * prefix whose uploads have moved to Flyerbase, so that a late event can't
   * put an old object over a new one.
   */
  owns?: (name: string) => boolean;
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
  constructor(private readonly opts: StorageMirrorOptions) {
    checkMetadataKeys(opts.metadata);
  }

  /**
   * sync mirrors the current state of one object. origin is recorded in the
   * ledger, e.g. the trigger's event type.
   */
  async sync(name: string, origin: string): Promise<StorageOutcome> {
    return this.syncTry(name, origin, false);
  }

  private async syncTry(name: string, origin: string, force: boolean): Promise<StorageOutcome> {
    const { db, storage, source, bucket } = this.opts;
    if (this.opts.owns && !this.opts.owns(name)) return "echo";
    if (isFolderMarker(name)) return "folder";
    const target = this.opts.rename ? this.opts.rename(name) : name;
    const lref = db.doc(objectLedgerPath(bucket, target));
    const file = source.file(name);
    let meta: GcsMetadata | undefined;
    try {
      [meta] = await file.getMetadata();
    } catch (e) {
      if (!notFound(e)) throw e;
    }
    // As the log has them: a read that lags would hide a newer upload or
    // delete, or upload an unchanged file again.
    const held = (await readCurrent(db, lref.path)).data() as ObjectLedger | undefined;
    if (meta) {
      const gen = `gcs:${meta.generation ?? meta.updated}`;
      const revision = String(meta.metageneration ?? "");
      const { metadata, omitted } = selectMetadata(meta, this.opts.metadata);
      const contentType = meta.contentType || "application/octet-stream";
      const selected = createHash("sha256").update(canonicalJSON({ metadata, omitted, contentType })).digest("hex");
      const sameBytes = held !== undefined && !held.deleted && held.hash === gen;
      if (!force && sameBytes && (!this.opts.metadata || (held.metageneration === revision && held.selected === selected))) {
        return "duplicate";
      }
      const entry: ObjectLedger = { path: `objects/${bucket}/${target}`, time: normTime(meta.updated ?? new Date()), origin, hash: gen, deleted: false };
      const record: ObjectRecord = {
        bucket, name: target, size: 0, md5Hash: "", contentType, metadata, omitted,
        source: { bucket: meta.bucket ?? "", name, generation: String(meta.generation ?? ""), metageneration: revision, updated: entry.time },
      };
      if (this.opts.metadata) Object.assign(entry, { metageneration: revision, selected });
      const returned = isReturned(meta);
      const known = sameBytes && this.opts.metadata ? ((await readCurrent(db, objectRecordPath(bucket, target))).data() as ObjectRecord | undefined) : undefined;
      if (!force && known && known.source.generation === record.source.generation) {
        // An edit of the metadata alone is no new upload.
        const kept = await this.record(lref, entry, { ...record, size: known.size, md5Hash: known.md5Hash });
        return kept ? "metadata" : "duplicate";
      }
      let body: Buffer;
      try {
        // The very bytes that the metadata is of.
        [body] = await (meta.generation === undefined ? file : source.file(name, { generation: meta.generation })).download();
      } catch (e) {
        // Replaced or deleted since the metadata was read: that has an event of its own.
        if (notFound(e)) return "duplicate";
        throw e;
      }
      // Objects stored as gzip are downloaded unpacked, so their hash is of other bytes.
      if (meta.md5Hash && !meta.contentEncoding && md5(body) !== meta.md5Hash) throw new Error(`download of ${name}: the bytes don't match the object's hash`);
      const first = returned || (this.opts.metadata && sameBytes && !force);
      // Mirrored before metadata was, or copied back from there: Flyerbase has
      // the bytes, and only the record is new.
      if (!first) await storage.put(bucket, target, body, meta.contentType);
      const kept = await this.record(lref, entry, { ...record, size: body.length, md5Hash: md5(body) });
      if (returned) return "echo";
      if (first) return kept ? "metadata" : "duplicate";
      // A newer state was mirrored while this upload ran, and this upload
      // may have landed after it: mirror the current state once more.
      if (!kept && !force) return this.syncTry(name, origin, true);
      return "uploaded";
    }
    if (!force && held?.deleted) {
      return "duplicate";
    }
    const had = await storage.delete(bucket, target);
    const kept = await this.record(lref, { path: `objects/${bucket}/${target}`, time: normTime(new Date()), origin, hash: "", deleted: true }, undefined);
    if (!kept && !force) return this.syncTry(name, origin, true);
    return had ? "deleted" : "duplicate";
  }

  /**
   * record writes the ledger entry unless a newer one landed meanwhile; false
   * then. A read may lag the entry that the last sync wrote. runTransaction
   * reads at least the version that a try lost to, and waits between tries.
   */
  private record(lref: ReturnType<Flyerbase["doc"]>, entry: ObjectLedger, record: ObjectRecord | undefined): Promise<boolean> {
    const { db, metadata } = this.opts;
    return db.runTransaction(
      async (tx) => {
        const cur = (await tx.get(lref)).data() as ObjectLedger | undefined;
        const rref = db.doc(`${objectCollection}/${lref.path.split("/")[1]}`);
        const had = metadata !== undefined && (await tx.get(rref)).exists;
        if (cur && isNewer(cur, entry)) return false;
        tx.set(lref, entry as unknown as Data);
        if (metadata && record) tx.set(rref, record as unknown as Data);
        else if (had) tx.delete(rref);
        return true;
      },
      { maxAttempts: 10 },
    );
  }
}

/** Whether a ledger entry is of a later state than b. Two edits can share a millisecond. */
function isNewer(a: ObjectLedger, b: ObjectLedger): boolean {
  if (a.time !== b.time) return a.time > b.time;
  if (a.deleted || b.deleted) return false;
  const n = (s: string | undefined) => BigInt(/^(?:gcs:)?(\d+)$/.exec(s ?? "")?.[1] ?? 0);
  if (a.hash !== b.hash) return n(a.hash) > n(b.hash);
  return n(a.metageneration) > n(b.metageneration);
}
