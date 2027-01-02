// Compares a Firebase bucket with the Flyerbase bucket it is mirrored into:
// which objects are there, their bytes, content types and selected metadata.

import type { Flyerbase } from "@flyerbase/web";
import { canonicalJSON, normTime, readCurrent } from "./mirror.js";
import { pool } from "./pool.js";
import {
  checkMetadataKeys,
  isFolderMarker,
  md5,
  objectRecordPath,
  selectMetadata,
  type GcsBucket,
  type GcsMetadata,
  type ObjectMetadataOptions,
  type ObjectRecord,
  type StorageClient,
  type StoredObject,
} from "./storage.js";

/** A bucket that can be listed, as firebase-admin's getStorage().bucket(name) can. */
export interface GcsListing extends GcsBucket {
  getFiles(query: { prefix?: string; maxResults: number; pageToken?: string; autoPaginate: false }): Promise<[{ name: string; metadata: GcsMetadata }[], { pageToken?: string } | null | undefined, ...unknown[]]>;
}

/** Every object of a bucket below a prefix. */
export async function* listGcs(bucket: GcsListing, prefix?: string): AsyncGenerator<{ name: string; metadata: GcsMetadata }> {
  for (let pageToken: string | undefined; ; ) {
    const [files, next] = await bucket.getFiles({ prefix, maxResults: 1000, autoPaginate: false, ...(pageToken ? { pageToken } : {}) });
    yield* files;
    pageToken = next?.pageToken;
    if (!pageToken) return;
  }
}

export type ObjectDifference =
  | "missing_in_flyerbase"
  | "missing_in_firebase"
  | "bytes_differ"
  | "content_type_differs"
  | "metadata_differs"
  /** Nothing proves that the bytes are the same: check with bytes. */
  | "unproven";

export interface StorageParityOptions {
  db: Flyerbase;
  storage: StorageClient;
  source: GcsListing;
  /** The Flyerbase bucket. */
  bucket: string;
  /** Only names below this folder, "users/" for example, on both sides. */
  prefix?: string;
  /** As in the mirror. With prefix, it must keep the folder's names together. */
  rename?: (name: string) => string;
  /** As in the mirror: also compare the selected metadata. */
  metadata?: ObjectMetadataOptions;
  /**
   * Download each object from Flyerbase and compare its hash. Without it,
   * sizes are compared, and the hash that the mirror recorded at the upload.
   */
  bytes?: boolean;
  /** Skip objects changed within this window: their events may be on the way. Default 60. */
  lagSeconds?: number;
  concurrency?: number;
  now?: () => Date;
}

export interface StorageParityReport {
  bucket: string;
  startedAt: string;
  finishedAt: string;
  /** Objects in Firebase and in Flyerbase. */
  firebase: number;
  flyerbase: number;
  matched: number;
  /** Changed too recently to compare. */
  skipped: number;
  total: number;
  counts: Partial<Record<ObjectDifference, number>>;
  /** Up to 100 of them. */
  differences: { name: string; kind: ObjectDifference }[];
  /** How many objects have custom metadata of this name that isn't mirrored. */
  omitted: Record<string, number>;
  /** How many objects have a property that Flyerbase has no counterpart for. */
  unsupported: Record<string, number>;
}

/** Properties of a Cloud Storage object that are not mirrored. */
const unsupported = [
  "cacheControl", "contentDisposition", "contentEncoding", "contentLanguage", "customTime",
  "eventBasedHold", "temporaryHold", "retentionExpirationTime", "kmsKeyName", "acl",
];

/** storageParity compares the two buckets. Its report has no metadata values, only names. */
export async function storageParity(opts: StorageParityOptions): Promise<StorageParityReport> {
  checkMetadataKeys(opts.metadata);
  const { db, storage, source, bucket } = opts;
  const now = opts.now ?? (() => new Date());
  const startedAt = now();
  const prefix = opts.prefix ?? "";
  if (prefix !== "" && !prefix.endsWith("/")) throw new Error("prefix must end with a slash");
  const recent = normTime(new Date(startedAt.getTime() - (opts.lagSeconds ?? 60) * 1000));
  const rename = opts.rename ?? ((n: string) => n);
  const rep: StorageParityReport = {
    bucket, startedAt: startedAt.toISOString(), finishedAt: "", firebase: 0, flyerbase: 0, matched: 0, skipped: 0, total: 0,
    counts: {}, differences: [], omitted: {}, unsupported: {},
  };
  const add = (name: string, kind: ObjectDifference) => {
    rep.total++;
    rep.counts[kind] = (rep.counts[kind] ?? 0) + 1;
    if (rep.differences.length < 100) rep.differences.push({ name, kind });
  };
  const count = (into: Record<string, number>, k: string) => (into[k] = (into[k] ?? 0) + 1);

  const there = new Map<string, StoredObject>();
  for await (const o of storage.list(bucket, prefix && rename(prefix).replace(/\/$/, ""))) there.set(o.name, o);
  rep.flyerbase = there.size;

  /** What differs, or undefined. */
  const compare = async (name: string, meta: GcsMetadata, o: StoredObject): Promise<ObjectDifference | undefined> => {
    // Of the last write: a record that isn't in the projection yet would read as "unproven".
    const rec = (await readCurrent(db, objectRecordPath(bucket, o.name))).data() as ObjectRecord | undefined;
    const same = rec !== undefined && rec.source.generation === String(meta.generation ?? "");
    // An object stored as gzip arrived unpacked: its own size and hash are of other bytes.
    const packed = meta.contentEncoding !== undefined && meta.contentEncoding !== "";
    if (!packed && meta.size !== undefined && Number(meta.size) !== o.size) return "bytes_differ";
    let want = packed ? undefined : meta.md5Hash;
    let have = same && rec.size === o.size ? rec.md5Hash : undefined;
    if (opts.bytes) {
      const got = await storage.get(bucket, o.name);
      if (!got) return "missing_in_flyerbase";
      have = md5(got.body);
      want ??= md5((await source.file(name, { generation: meta.generation }).download())[0]);
    } else if (have !== undefined && want === undefined) {
      want = have; // recorded from the bytes of this generation
    }
    if (have === undefined || want === undefined) return "unproven";
    if (have !== want) return "bytes_differ";
    if ((meta.contentType || "application/octet-stream") !== o.contentType) return "content_type_differs";
    if (opts.metadata && canonicalJSON(rec?.metadata ?? {}) !== canonicalJSON(selectMetadata(meta, opts.metadata).metadata)) return "metadata_differs";
    return undefined;
  };

  let batch: { name: string; metadata: GcsMetadata }[] = [];
  const flush = async () => {
    await pool(batch, opts.concurrency ?? 8, async ({ name, metadata }) => {
      for (const k of selectMetadata(metadata, opts.metadata).omitted) count(rep.omitted, k);
      for (const k of unsupported) if ((metadata as Record<string, unknown>)[k]) count(rep.unsupported, k);
      const target = rename(name);
      const o = there.get(target);
      there.delete(target);
      if (metadata.updated && normTime(metadata.updated) > recent) return void rep.skipped++;
      const d = o ? await compare(name, metadata, o) : "missing_in_flyerbase";
      if (d) add(name, d);
      else rep.matched++;
    });
    batch = [];
  };
  for await (const f of listGcs(source, prefix || undefined)) {
    if (isFolderMarker(f.name)) continue; // a folder marker, which the Storage API doesn't take
    rep.firebase++;
    if (batch.push(f) >= 500) await flush();
  }
  await flush();
  // Uploaded to Firebase after it was listed, or deleted there a moment ago: a second run tells.
  for (const name of there.keys()) add(name, "missing_in_firebase");
  rep.finishedAt = now().toISOString();
  return rep;
}

/** The report as Prometheus text. */
export function storageParityMetrics(r: StorageParityReport): string {
  const kinds: ObjectDifference[] = ["missing_in_flyerbase", "missing_in_firebase", "bytes_differ", "content_type_differs", "metadata_differs", "unproven"];
  return [
    "# HELP firebase_storage_parity_differences Objects that differ between the buckets.",
    "# TYPE firebase_storage_parity_differences gauge",
    ...kinds.map((k) => `firebase_storage_parity_differences{bucket="${r.bucket}",kind="${k}"} ${r.counts[k] ?? 0}`),
    "# HELP firebase_storage_parity_last_run_timestamp_seconds When the check finished.",
    "# TYPE firebase_storage_parity_last_run_timestamp_seconds gauge",
    `firebase_storage_parity_last_run_timestamp_seconds ${Math.floor(Date.parse(r.finishedAt) / 1000)}`,
    "",
  ].join("\n");
}
