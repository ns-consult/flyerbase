// The way back for Cloud Storage: copies what changed in a Flyerbase bucket
// since its uploads moved there to the Firebase bucket, and says whether old
// readers can go back (docs/migrating-from-firebase.md, "6. Flip writes").
//
// It compares the two buckets, so it needs no events and can be run again
// after a crash. One side owns a prefix at any time: writes are paused before
// it moves in either direction.

import type { Data, Flyerbase } from "@flyerbase/web";
import type { Source } from "./backfill.js";
import { childCollections } from "./backfill.js";
import { canonicalJSON, normTime, readCurrent } from "./mirror.js";
import { parityCollection } from "./parity.js";
import { pool } from "./pool.js";
import {
  isFolderMarker,
  isReturned,
  md5,
  objectRecordPath,
  returnMark,
  selectMetadata,
  type GcsFile,
  type GcsMetadata,
  type ObjectMetadataOptions,
  type ObjectRecord,
  type StorageClient,
} from "./storage.js";
import { listGcs, storageParity, type GcsListing, type StorageParityReport } from "./storage-parity.js";
import { parseStorageURL, storageAPIPath } from "./urls.js";

/** One object that can be written, as firebase-admin's bucket.file(name) can. */
export interface GcsWritableFile extends GcsFile {
  save(body: Buffer, opts: { resumable: false; validation: "md5"; metadata: { contentType: string; metadata: Record<string, string> }; preconditionOpts: { ifGenerationMatch: number | string } }): Promise<unknown>;
  setMetadata(meta: { contentType?: string; metadata: Record<string, string | null> }, opts: { ifGenerationMatch: number | string; ifMetagenerationMatch: number | string }): Promise<unknown>;
  delete(opts: { ifGenerationMatch: number | string }): Promise<unknown>;
}

/** A Firebase bucket to write to, as firebase-admin's getStorage().bucket(name) gives it. */
export interface GcsWritableBucket extends GcsListing {
  file(name: string, opts?: { generation?: string | number }): GcsWritableFile;
}

export interface StorageSliceOptions {
  /** Names the slice; its reports are stored under it. */
  name: string;
  db: Flyerbase;
  storage: StorageClient;
  /** The Firebase bucket. */
  firebase: GcsWritableBucket;
  /** The Flyerbase bucket. */
  bucket: string;
  /** The folder that moves, with a slash at its end; default the whole bucket. */
  prefix?: string;
  /** As in the mirror: Firebase name to Flyerbase name; and its inverse. */
  rename?: { to(firebase: string): string; from(flyerbase: string): string };
  metadata?: ObjectMetadataOptions;
  concurrency?: number;
}

/** Where a slice's baseline is stored. */
export function storageSwitchPath(name: string): string {
  return `${parityCollection}/storage-switch-${name}`;
}
/** Where the report of its return is stored. */
export function storageReturnPath(name: string): string {
  return `${parityCollection}/storage-return-${name}`;
}

/** What was so when a prefix moved to Flyerbase. */
export interface StorageBaseline {
  name: string;
  bucket: string;
  prefix: string;
  /** When the comparison began: Firebase takes no uploads to the prefix from here on. */
  switchedAt: string;
  /** Both buckets had the same objects, compared byte by byte. */
  equal: boolean;
  objects: number;
}

const parityOf = (o: StorageSliceOptions) =>
  storageParity({ db: o.db, storage: o.storage, source: o.firebase, bucket: o.bucket, prefix: o.prefix, rename: o.rename?.to, metadata: o.metadata, concurrency: o.concurrency, bytes: true, lagSeconds: 0 });

/**
 * startStorageSwitch compares every byte of the slice and stores the result as
 * its baseline. Run it with uploads to Firebase paused, and move them to
 * Flyerbase only if the baseline is equal. The way back rests on it: an object
 * that Firebase had, and Flyerbase no longer has, was deleted on Flyerbase.
 */
export async function startStorageSwitch(opts: StorageSliceOptions): Promise<{ baseline: StorageBaseline; report: StorageParityReport }> {
  const report = await parityOf(opts);
  const baseline: StorageBaseline = {
    name: opts.name, bucket: opts.bucket, prefix: opts.prefix ?? "", switchedAt: normTime(report.startedAt), equal: report.total === 0 && report.skipped === 0, objects: report.matched,
  };
  await opts.db.doc(storageSwitchPath(opts.name)).set(baseline as unknown as Data);
  return { baseline, report };
}

/** What was done about one object. */
export type ReturnOutcome =
  | "copied"
  /** Only its content type or metadata was changed. */
  | "metadata"
  | "deleted"
  | "duplicate"
  /** Firebase has a later upload by a client. It stays, and someone must decide. */
  | "conflict"
  /** Flyerbase has no such object, or another one, and there is no proof of which side changed. */
  | "unproven";

const codeOf = (e: unknown) => Number((e as { code?: unknown; status?: unknown })?.code ?? (e as { status?: unknown })?.status);

/**
 * returnObject makes one object in Firebase what it is on Flyerbase. name is
 * Flyerbase's. Every write names the generation that it replaces, so a copy
 * that was overtaken fails and starts again with what is there now, and a
 * second one finds nothing to do. A copied object keeps its download tokens, so
 * the URLs in documents still open it.
 */
export async function returnObject(name: string, opts: StorageSliceOptions, baseline: StorageBaseline | undefined): Promise<ReturnOutcome> {
  const target = opts.rename ? opts.rename.from(name) : name;
  const file = opts.firebase.file(target);
  for (let attempt = 1; ; attempt++) {
    // Firebase first: what Flyerbase has is then at least as new.
    let meta: GcsMetadata | undefined;
    try {
      [meta] = await file.getMetadata();
    } catch (e) {
      if (codeOf(e) !== 404) throw e;
    }
    const got = await opts.storage.get(opts.bucket, name);
    if (!got && !meta) return "duplicate";
    const rec = (await readCurrent(opts.db, objectRecordPath(opts.bucket, name))).data() as ObjectRecord | undefined;
    // Neither from here nor from before the switch: a client wrote it in Firebase since.
    const theirs = meta !== undefined && !isReturned(meta) && baseline !== undefined && normTime(meta.updated ?? new Date()) >= baseline.switchedAt;
    const at = { ifGenerationMatch: meta?.generation ?? 0 };
    try {
      if (!got) {
        if (theirs) return "conflict";
        if (!baseline?.equal && !isReturned(meta!)) return "unproven";
        await file.delete(at);
        return "deleted";
      }
      const hash = md5(got.body);
      // An object stored as gzip was mirrored unpacked: its record has the hash of that.
      const same = meta !== undefined && (meta.md5Hash === hash || (rec?.md5Hash === hash && rec.source.generation === String(meta.generation)));
      if (!same && theirs) return "conflict";
      // Without the time of the switch, nobody can tell which of the two is later.
      if (!same && meta && !baseline && !isReturned(meta)) return "unproven";
      const own = Object.fromEntries(Object.entries(meta?.metadata ?? {}).flatMap(([k, v]) => (v === null || v === undefined ? [] : [[k, String(v)]])));
      const wanted = opts.metadata && rec ? selectMetadata({ metadata: rec.metadata }, opts.metadata).metadata : undefined;
      if (same) {
        const has = selectMetadata(meta!, opts.metadata).metadata;
        const tags = wanted !== undefined && canonicalJSON(wanted) !== canonicalJSON(has);
        const type = (meta!.contentType || "application/octet-stream") !== got.contentType;
        if (!tags && !type) return "duplicate";
        if (theirs) return "conflict";
        // null removes an entry; the others stay.
        const gone = tags ? Object.fromEntries(Object.keys(has).filter((k) => !(k in wanted!)).map((k) => [k, null])) : {};
        await file.setMetadata({ ...(type ? { contentType: got.contentType } : {}), metadata: { ...(tags ? wanted : {}), ...gone, [returnMark]: hash } }, { ...at, ifMetagenerationMatch: meta!.metageneration ?? 0 });
        return "metadata";
      }
      const tokens = own.firebaseStorageDownloadTokens;
      await file.save(got.body, {
        resumable: false,
        validation: "md5",
        metadata: { contentType: got.contentType, metadata: { ...(wanted ?? selectMetadata(meta ?? {}, opts.metadata).metadata), ...(tokens ? { firebaseStorageDownloadTokens: tokens } : {}), [returnMark]: hash } },
        preconditionOpts: at,
      });
      return "copied";
    } catch (e) {
      // Written meanwhile, or gone: look again.
      if (![404, 412].includes(codeOf(e)) || attempt >= 10) throw e;
      await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
    }
  }
}

/** A Storage object that a document names. */
export interface DocumentReferenceToObject {
  /** The document, */
  path: string;
  /** the field, */
  field: string;
  /** and its value: a Firebase URL, or a Storage API path. */
  value: string;
}

/** Every Storage reference in the documents that old readers use, those of subcollections included. */
export async function* objectReferences(source: Source, collections: string[], pageSize = 300): AsyncGenerator<DocumentReferenceToObject> {
  function* strings(v: unknown, field: string): Generator<[string, string]> {
    if (typeof v === "string") yield [field, v];
    else if (Array.isArray(v)) for (const [i, x] of v.entries()) yield* strings(x, field ? `${field}.${i}` : String(i));
    else if (v !== null && typeof v === "object" && Object.getPrototypeOf(v) === Object.prototype) for (const [k, x] of Object.entries(v)) yield* strings(x, field ? `${field}.${k}` : k);
  }
  const stack = [...collections].reverse();
  while (stack.length > 0) {
    const coll = stack.pop()!;
    for (let after: string | undefined; ; ) {
      const docs = await source.page(coll, after, pageSize);
      for (const d of docs) for (const [field, value] of strings(d.data, "")) if (parseStorageURL(value) || /^\/v1\/buckets\/[^/]+\/objects\//.test(value)) yield { path: d.path, field, value };
      if (docs.length < pageSize) break;
      after = docs[docs.length - 1].path.slice(coll.length + 1);
    }
    stack.push(...(await childCollections(source, coll, 8)).reverse());
  }
}

export interface StorageReturnOptions extends StorageSliceOptions {
  /** The Firebase bucket's name, for references. */
  firebaseBucket?: string;
  /** What documents refer to, such as objectReferences(source, ["posts"]). Without it the report isn't ready. */
  references?: AsyncIterable<DocumentReferenceToObject> | Iterable<DocumentReferenceToObject>;
}

export interface StorageReturnReport {
  name: string;
  startedAt: string;
  finishedAt: string;
  /** Old readers can go back to the Firebase bucket. */
  ready: boolean;
  /** Why not. */
  reasons: string[];
  counts: Partial<Record<ReturnOutcome | "failed", number>>;
  /** Up to 100 objects that someone must look at. */
  problems: { name: string; problem: string }[];
  /** Objects that are the same on both sides, compared byte by byte after the copy. */
  verified: number;
  /** References checked, and those that an old reader can't open. */
  references: number;
  broken: number;
}

/**
 * storageReturn copies a slice back and checks the result. Pause writes to it
 * on Flyerbase first. It is safe to stop and to run again. Move readers back
 * only when the report is ready: every object was compared after the copy, none
 * is in doubt, and every reference in the documents opens.
 */
export async function storageReturn(opts: StorageReturnOptions): Promise<StorageReturnReport> {
  const { db, storage, firebase, bucket } = opts;
  const prefix = opts.prefix ?? "";
  if (prefix !== "" && !prefix.endsWith("/")) throw new Error("prefix must end with a slash");
  const rep: StorageReturnReport = { name: opts.name, startedAt: new Date().toISOString(), finishedAt: "", ready: false, reasons: ["it hasn't finished"], counts: {}, problems: [], verified: 0, references: 0, broken: 0 };
  // An interrupted run leaves no old verdict.
  await db.doc(storageReturnPath(opts.name)).set(rep as unknown as Data);
  const reasons: string[] = [];
  const problem = (name: string, what: string) => {
    if (rep.problems.length < 100) rep.problems.push({ name, problem: what });
  };
  const stored = (await readCurrent(db, storageSwitchPath(opts.name))).data() as StorageBaseline | undefined;
  const baseline = stored && stored.bucket === bucket && stored.prefix === prefix ? stored : undefined;
  if (!baseline) reasons.push("there is no baseline of this prefix from before the switch (startStorageSwitch)");
  else if (!baseline.equal) reasons.push("the buckets were not equal when the prefix moved");

  try {
    const names = new Set<string>();
    const folder = (opts.rename && prefix ? opts.rename.to(prefix) : prefix).replace(/\/$/, "");
    for await (const o of storage.list(bucket, folder)) names.add(o.name);
    for await (const f of listGcs(firebase, prefix || undefined)) if (!isFolderMarker(f.name)) names.add(opts.rename ? opts.rename.to(f.name) : f.name);
    await pool([...names], opts.concurrency ?? 8, async (name) => {
      let what: ReturnOutcome | "failed";
      try {
        what = await returnObject(name, opts, baseline);
        if (what === "conflict" || what === "unproven") problem(name, what);
      } catch (e) {
        what = "failed";
        problem(name, `failed: ${e instanceof Error ? e.message : String(e)}`);
      }
      rep.counts[what] = (rep.counts[what] ?? 0) + 1;
    });
    for (const k of ["failed", "conflict", "unproven"] as const) if (rep.counts[k]) reasons.push(`${rep.counts[k]} objects: ${k}`);

    const after = await parityOf(opts);
    rep.verified = after.matched;
    if (after.total > 0) reasons.push(`${after.total} objects differ after the copy`);
    for (const d of after.differences) problem(d.name, d.kind);
  } catch (e) {
    reasons.push(`the buckets could not be listed or compared in full: ${e instanceof Error ? e.message : String(e)}`);
  }

  if (!opts.references) reasons.push("the documents' references were not checked");
  else {
    try {
      const tokensOf = new Map<string, Promise<string[] | undefined>>();
      const tokens = (name: string) => {
        if (!tokensOf.has(name)) {
          tokensOf.set(name, firebase.file(name).getMetadata().then(
            ([m]) => String(m.metadata?.firebaseStorageDownloadTokens ?? "").split(",").filter(Boolean),
            (e) => { if (codeOf(e) === 404) return undefined; throw e; },
          ));
        }
        return tokensOf.get(name)!;
      };
      for await (const r of opts.references) {
        const ref = parseStorageURL(r.value);
        let why: string | undefined;
        if (!ref) {
          if (!r.value.startsWith(storageAPIPath(bucket, ""))) continue;
          why = "names Flyerbase, which an old reader can't open";
        } else {
          if (opts.firebaseBucket !== undefined && ref.bucket !== opts.firebaseBucket) continue;
          const has = await tokens(ref.name);
          const token = r.value.startsWith("https://firebasestorage.") ? new URL(r.value).searchParams.get("token") : null;
          if (!has) why = "names an object that Firebase doesn't have";
          else if (token && !has.includes(token)) why = "has a download token that the object no longer has";
        }
        rep.references++;
        if (why) {
          rep.broken++;
          problem(`${r.path} ${r.field}`, why);
        }
      }
      if (rep.broken > 0) reasons.push(`${rep.broken} references in documents don't open`);
    } catch (e) {
      reasons.push(`the documents could not be read in full: ${e instanceof Error ? e.message : String(e)}`);
    }
  }
  rep.reasons = reasons;
  rep.ready = reasons.length === 0;
  rep.finishedAt = new Date().toISOString();
  await db.doc(storageReturnPath(opts.name)).set(rep as unknown as Data);
  return rep;
}
