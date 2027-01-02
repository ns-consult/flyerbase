// Flyerbase web SDK: a client for the Data API and the realtime gateway.
// See sdk/web/README.md.

import type { Cache, CachedDoc, PendingWrite } from "./cache.js";
export {
  RemoteConfig,
  type ConfigUpdate,
  type EvaluationContext,
  type FlagDetails,
  type RemoteConfigOptions,
} from "./config.js";
import { compare, cursorAt, DOCUMENT_ID, formatFieldPath, inScope, matches, parseFieldPath, reversed, type FilterShape } from "./match.js";
export type { FilterShape } from "./match.js";
import { eventPosition, readEvents } from "./sse.js";
import { RemoteConfig, type RemoteConfigOptions } from "./config.js";
import { BucketReference } from "./storage.js";
export {
  BucketReference,
  ObjectReference,
  type ListOptions,
  type ListedFile,
  type Listing,
  type ObjectInfo,
  type SignedURL,
  type UploadData,
  type UploadOptions,
} from "./storage.js";
import { plainData, plainSnapshot, typedDocument, typedQuery, type Converter, type PartialWithFieldValue, type WithFieldValue } from "./typed.js";
export { like, plainData, typedDocument, typedQuery, typedSnapshot, type Converter, type PartialWithFieldValue, type WithFieldValue } from "./typed.js";
import { FieldValue, takeFieldValues, transformed, wireTransform, withResults, type Transform } from "./field-values.js";
export { arrayRemove, arrayUnion, deleteField, increment, serverTimestamp, FieldValue, type Transform } from "./field-values.js";
import { decodeData, encodeData, encodeFilterValue, encodeValue, nextTypes, type RefLike, type TypeMap } from "./types.js";

export { Bytes, GeoPoint, Timestamp, type TypeMap } from "./types.js";
/** Turns data and its type map (from a document event, say) into the value classes; ref makes a reference from its path. */
export { decodeData } from "./types.js";

export { refreshToken, type RefreshSession, type RefreshTokenOptions } from "./refresh-token.js";

export {
  indexedDBCache,
  memoryCache,
  type Cache,
  type CachedDoc,
  type CachedQuery,
  type PendingWrite,
} from "./cache.js";

export type Data = { [field: string]: unknown };

/**
 * A field path from its segments, for a field name that is not an
 * identifier: fieldPath("address", "zip code") is "address.`zip code`".
 * Queries, orders and DocumentSnapshot.get take it wherever they take a field.
 */
export function fieldPath(...segments: string[]): string {
  return formatFieldPath(segments);
}

/** The segments of a field path; throws if it is not one. */
export { parseFieldPath };

export type TokenSource = string | undefined | (() => string | undefined | Promise<string | undefined>);

export interface FlyerbaseOptions {
  /** Base URL of the Data API, e.g. https://api.example.com. */
  url: string;
  /**
   * Base URL of the realtime gateway. Defaults to url: the edge routes
   * /v1/listen to the gateway.
   */
  realtimeUrl?: string;
  /** The caller's bearer token, or a function that returns a fresh one, such as refreshToken() gives. */
  token?: TokenSource;
  /** fetch to use; defaults to the global one. */
  fetch?: typeof fetch;
  /**
   * Keep what the client reads, so reads work offline: memoryCache() or
   * indexedDBCache(name). Without one, every read goes to the server.
   */
  cache?: Cache;
  /**
   * With a cache: keep document writes that can't reach the server and send
   * them, in order, when it is back. Each is sent with the version it was
   * based on, so one that lost to another change fails with 409 instead of
   * overwriting it.
   */
  offlineWrites?: boolean;
  /**
   * Called when a queued write is refused on replay: a 409 conflict, or the
   * rules saying no. The write is dropped and the document re-read.
   */
  onWriteError?: (write: PendingWrite, error: FlyerbaseError) => void;
}

/**
 * Where a read comes from. default: the server, or the cache when the
 * server can't be reached. server: the server only. cache: the cache only.
 */
export type Source = "default" | "server" | "cache";

/**
 * How much a read has to have seen. strong: every write that was committed
 * before it, by whoever and through any server, at the cost of a question to
 * the log. eventual, the default: what the projection has now.
 */
export type Consistency = "eventual" | "strong";

export interface GetOptions {
  /** Wait until the projection has caught up with this version (server reads). */
  minVersion?: number;
  /** A strong read never answers from the cache: if the server can't be reached, it fails. */
  consistency?: Consistency;
  source?: Source;
}

/** Task payload and optional scheduling for Flyerbase.enqueue(). */
export interface TaskOptions {
  /** Task payload as JSON (required; null is valid). */
  data: unknown;
  /** Optional task id for deduplication; reusing an id makes retries safe. */
  id?: string;
  /** Schedule the task to run at this time (at most 30 days ahead; cannot be combined with delaySeconds). */
  at?: Date;
  /** Delay the task by this many whole seconds (0 to 30 days; cannot be combined with at). */
  delaySeconds?: number;
}

/** Answer returned by Flyerbase.enqueue(). */
export interface TaskResult {
  /** Task id (the caller's id or the one assigned by the API). */
  id: string;
  /** Scheduled time as a Date, or undefined when the API does not return one. */
  at: Date | undefined;
  /** True when a task with the same id already existed in the queue. */
  duplicate: boolean;
  /** True when a duplicate task is still pending execution. */
  pending: boolean;
}

function retryAfter(res: Response): number | undefined {
  const s = Number(res.headers.get("Retry-After") ?? NaN);
  return s >= 0 ? s : undefined;
}

/** Options for a query. */
export interface QueryGetOptions extends GetOptions {
  /** On a database with several shards: wait for what an earlier result's positions had. */
  minPositions?: number[];
}

/** What an aggregation waits for, as in QueryGetOptions. */
export type AggregateOptions = Pick<QueryGetOptions, "minVersion" | "minPositions" | "consistency">;

export interface ListenOptions {
  includeMetadataChanges?: boolean;
  /** strong: the first call has every write that was committed before the listener started. */
  consistency?: Consistency;
}

/** An error from the Data API, with its HTTP status. */
export class FlyerbaseError extends Error {
  constructor(
    readonly status: number,
    message: string,
    /** On a version conflict: the document that moved, and its version in the log. */
    readonly conflictAt?: { path: string; version: number },
    /** When throttled: how many seconds to wait, if the server said. */
    readonly retryAfter?: number,
  ) {
    super(message);
    this.name = "FlyerbaseError";
  }
  /** The write lost to a concurrent one, or a read in a transaction moved. */
  get conflict(): boolean {
    return this.status === 409;
  }
  /** Too many requests from this user or address: try again after retryAfter seconds. */
  get throttled(): boolean {
    return this.status === 429;
  }
}

/** The result of a write. version is the document's new version. */
export interface WriteResult {
  path: string;
  version: number;
  eventId: string;
  rulesetRevision: string;
  /** What the write's transforms came to, in their order; null for lists. */
  transformResults?: unknown[];
}

export interface WriteOptions {
  /** The version the document must have (0: it must not exist). */
  ifVersion?: number;
}

export interface SetOptions extends WriteOptions {
  /**
   * Write only the fields that the data has, in its maps too, and keep the
   * others; creates the document if it isn't there.
   */
  merge?: boolean;
  /**
   * Write only these fields of the data (dotted paths allowed), each of them
   * whole, and keep the others; creates the document if it isn't there. The
   * data must have every one of them, and what else it has is left out.
   */
  mergeFields?: readonly string[];
}

export class DocumentSnapshot<T = Data> {
  constructor(
    readonly path: string,
    private readonly fields: Data | undefined,
    /** The document's version: the log sequence of its last change; 0 if it does not exist. */
    readonly version: number,
    /** True when this came from the local cache, not the server. */
    readonly fromCache = false,
    /**
     * True when this includes writes of this client that the server has
     * not confirmed yet (latency compensation, in listeners).
     */
    readonly hasPendingWrites = false,
    /** @internal The type map of fields (ADR-0016): the values that are not plain JSON. */
    readonly types?: TypeMap,
    /** @internal For document references in the data. */
    private readonly db?: Flyerbase,
  ) {}
  /** The document itself, to write to it or to go on from it. */
  get ref(): DocumentReference<T> {
    if (!this.db) throw new Error(`${this.path}: this snapshot was made without a database`);
    return new DocumentReference(this.db, this.path);
  }
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  get exists(): boolean {
    return this.fields !== undefined;
  }
  /**
   * The document's fields. Timestamps, bytes, geopoints and document
   * references come back as Timestamp, Bytes, GeoPoint and DocumentReference.
   */
  data(): T | undefined {
    if (this.fields === undefined) return undefined;
    const db = this.db;
    return decodeData(structuredClone(this.fields), this.types, (p) => (db ? new DocumentReference(db, p) : p)) as T;
  }
  /** @internal The fields as the Data API holds them: plain JSON, with types naming the rest. */
  raw(): Data | undefined {
    return this.fields === undefined ? undefined : structuredClone(this.fields);
  }
  get(field: string): unknown {
    let cur: unknown = this.data();
    let segs: string[];
    try {
      segs = parseFieldPath(field);
    } catch {
      segs = field.split("."); // not a field path: plain dotted names, as before
    }
    for (const seg of segs) {
      if (cur === null || typeof cur !== "object") return undefined;
      cur = (cur as Data)[seg];
    }
    return cur;
  }
}

export type ChangeType = "added" | "modified" | "removed";

export interface DocumentChange<T = Data> {
  type: ChangeType;
  doc: DocumentSnapshot<T>;
  /** Where the document was in the list, once the changes before this one are applied; -1 if it is new. */
  oldIndex: number;
  /** Where it goes then, with itself taken out; -1 if it was removed. */
  newIndex: number;
}

export class QuerySnapshot<T = Data> {
  constructor(
    readonly docs: DocumentSnapshot<T>[],
    /** The log sequence the results are consistent with. */
    readonly readAt: number,
    /** Changes since the previous snapshot of a listener; all added for the first. */
    readonly changes: DocumentChange<T>[],
    /** Cursor for the next page, for get(). */
    readonly nextCursor?: string,
    /** True when this came from the local cache, not the server. */
    readonly fromCache = false,
    /**
     * For get() on a database with several shards: the sequence of each
     * shard's log the results are consistent with. readAt is then no version
     * to wait for: pass these to the next page as minPositions.
     */
    readonly positions?: number[],
  ) {}
  /** True when a document in it includes writes the server has not confirmed. */
  get hasPendingWrites(): boolean {
    return this.docs.some((d) => d.hasPendingWrites);
  }
  get size(): number {
    return this.docs.length;
  }
  get empty(): boolean {
    return this.docs.length === 0;
  }
  forEach(fn: (doc: DocumentSnapshot<T>) => void): void {
    for (const d of this.docs) fn(d);
  }
}

/** @internal Says for each change from the list before to the list after where its document was and goes. */
export function placed<C extends { type: ChangeType; doc: { path: string } }>(
  changes: C[],
  before: readonly { path: string }[],
  after: readonly { path: string }[],
): (C & { oldIndex: number; newIndex: number })[] {
  const list = before.map((d) => d.path);
  const at = new Map(after.map((d, i) => [d.path, i]));
  // The documents that still have to move aren't counted on: they may be anywhere.
  const waiting = new Set(changes.map((c) => c.doc.path));
  return changes.map((c) => {
    const { path } = c.doc;
    const oldIndex = c.type === "added" ? -1 : list.indexOf(path);
    if (oldIndex >= 0) list.splice(oldIndex, 1);
    waiting.delete(path);
    if (c.type === "removed") return { ...c, oldIndex, newIndex: -1 };
    const mine = at.get(path)!;
    let newIndex = list.length;
    while (newIndex > 0 && (waiting.has(list[newIndex - 1]) || at.get(list[newIndex - 1])! > mine)) newIndex--;
    list.splice(newIndex, 0, path);
    return { ...c, oldIndex, newIndex };
  });
}

/** A change as the gateway tells it. */
type WireChange = Pick<DocumentChange, "type" | "doc">;

/** Every document as new, as the first snapshot has them. */
const allAdded = (docs: DocumentSnapshot[]): DocumentChange[] => docs.map((doc, newIndex) => ({ type: "added", doc, oldIndex: -1, newIndex }));

export type Unsubscribe = () => void;

export type WhereOp =
  | "=="
  | "!="
  | "<"
  | "<="
  | ">"
  | ">="
  | "in"
  | "not-in"
  | "array-contains"
  | "array-contains-any";

/** A field filter, for or() and and(). */
export function filter(field: string, op: WhereOp, value: unknown): FilterShape {
  return { field, op, value };
}

/** Matches documents that match any of the filters. */
export function or(...filters: FilterShape[]): FilterShape {
  return { or: filters };
}

/** Matches documents that match every filter. */
export function and(...filters: FilterShape[]): FilterShape {
  return { and: filters };
}

/**
 * The field that filters and orders by the document path, as Firestore's
 * documentId(). Values are document paths, or ids in a collection query.
 */
export function documentId(): string {
  return DOCUMENT_ID;
}

/** One aggregation: count(), sum(field) or average(field). */
export interface AggregateField {
  op: "count" | "sum" | "avg";
  field?: string;
  upTo?: number;
}

/** Counts the matching documents, stopping at upTo when given. */
export function count(opts: { upTo?: number } = {}): AggregateField {
  return { op: "count", ...(opts.upTo !== undefined && { upTo: opts.upTo }) };
}

/** Adds the field's numeric values; 0 when there are none. */
export function sum(field: string): AggregateField {
  return { op: "sum", field };
}

/** The mean of the field's numeric values; null when there are none. */
export function average(field: string): AggregateField {
  return { op: "avg", field };
}

/** An aggregation's result: one value per alias, as of readAt. */
export interface AggregateSnapshot<T extends Record<string, AggregateField>> {
  data: { [K in keyof T]: T[K]["op"] extends "avg" ? number | null : number };
  readAt: number;
  /** Each shard's, as in QuerySnapshot. */
  positions?: number[];
  omittedRules?: string[];
}

interface QueryJSON {
  collection?: string;
  collectionGroup?: string;
  where?: FilterShape[];
  orderBy?: { field: string; direction: "asc" | "desc" }[];
  limit?: number;
  startAt?: string;
  startAfter?: string;
}

/** The most documents in one answer of the Data API. */
const MAX_PAGE = 1000;

interface QueryPage {
  documents: DocJSON[];
  readAt: number;
  positions?: number[];
  nextCursor?: string;
}

interface DocJSON {
  path: string;
  data: Data;
  version: number;
  types?: TypeMap;
}

const toSnapshot = (d: DocJSON, db: Flyerbase) => new DocumentSnapshot(d.path, d.data, d.version, false, false, d.types, db);
const cachedSnapshot = (d: CachedDoc, db: Flyerbase, pending = false) => new DocumentSnapshot(d.path, d.data, d.version, true, pending, d.types, db);
const toCached = (s: DocumentSnapshot): CachedDoc => ({ path: s.path, data: s.raw(), version: s.version, ...(s.types && { types: s.types }) });
/** A reference of this SDK, of @flyerbase/web-firestore (by its methods, which no data has) or of Firebase. */
const isRef = (v: unknown): v is RefLike => {
  if (v instanceof DocumentReference) return true;
  const o = v as { path?: unknown; set?: unknown; onSnapshot?: unknown; type?: unknown; firestore?: unknown; withConverter?: unknown } | null;
  if (o === null || typeof o !== "object" || typeof o.path !== "string") return false;
  return (typeof o.set === "function" && typeof o.onSnapshot === "function") || (o.type === "document" && typeof o.withConverter === "function");
};
/** A write's data in the Data API's form, with its type map and transforms if it has any. */
function encodeWrite<O extends "create" | "set" | "update" | "merge">(op: O, data: Data): { op: O; data: Data; types?: TypeMap; transforms?: Transform[] } {
  const taken = takeFieldValues(op, data, isRef);
  const e = encodeData(taken.data, isRef, op === "update" || op === "merge");
  return {
    op,
    data: e.data,
    ...(Object.keys(e.types).length > 0 && { types: e.types }),
    ...(taken.transforms.length > 0 && { transforms: taken.transforms }),
  };
}

/** A write of this client, as its listeners show it. */
interface LocalWrite {
  w: PendingWrite;
  /** The version that it produced, once the server has it. */
  version?: number;
  /** Whether the cache has it, sent or queued. */
  cached?: boolean;
}

/** A document's fields in the Data API's form, with their types. */
const encoded = (data: Data | undefined): { data?: Data; types?: TypeMap } => (data ? encodeData(data, isRef) : {});

/** A set's data in the Data API's form. With mergeFields it is an update's that may also create the document. */
function encodeSet(data: Data, { merge, mergeFields }: SetOptions) {
  if (!mergeFields) return encodeWrite(merge ? "merge" : "set", data);
  return { ...encodeWrite("update", named(data, mergeFields)), op: "merge" as const };
}

/** @internal The named fields of the data, by their paths. */
export function named(data: Data, fields: readonly string[]): Data {
  const paths = [...new Set(fields)].map((f) => parseFieldPath(f));
  const out: Data = {};
  for (const p of paths) {
    let cur: unknown = data;
    for (const s of p) {
      if (cur === null || typeof cur !== "object" || Array.isArray(cur) || !Object.hasOwn(cur, s)) {
        throw new FlyerbaseError(400, `mergeFields names ${formatFieldPath(p)}, which the data doesn't have`);
      }
      cur = (cur as Data)[s];
    }
    // Firebase's web SDK takes the field away first, and counts from nothing. Neither that nor the
    // right sum would be the same on both sides of a seam.
    const op = cur instanceof FieldValue ? cur.op : undefined;
    if (op === "increment" || op === "arrayUnion" || op === "arrayRemove") {
      throw new FlyerbaseError(400, `mergeFields names ${formatFieldPath(p)}, an ${op}(): use update(), or set() with merge`);
    }
    // A map that is named is written whole, with all that is named in it.
    if (!paths.some((q) => q.length < p.length && q.every((s, i) => s === p[i]))) out[formatFieldPath(p)] = cur;
  }
  return out;
}

/** The write as /v1/batch takes it. */
function wireWrite(w: PendingWrite & { ifVersion?: number | "previous" }): BatchWriteJSON {
  const byPath = w.op === "update" || w.op === "merge";
  return {
    op: w.op,
    path: w.path,
    ...(w.data && { data: byPath ? applyUpdate({}, w.data) : w.data }),
    ...(byPath && { updateMask: Object.keys(w.data ?? {}) }),
    ...(w.types && { types: w.types }),
    ...(w.transforms && { transforms: w.transforms.map(wireTransform) }),
    ...(typeof w.ifVersion === "number" && { ifVersion: w.ifVersion }),
  };
}

/** The write with the values that its transforms came to. */
const answered = <W extends PendingWrite>(w: W, r: WriteResult): W => (w.transforms ? { ...w, transforms: withResults(w.transforms, r.transformResults) } : w);

/** A write that only counts, adds to lists or sets times: what others wrote meanwhile doesn't matter to it. */
const onlyTransforms = (w: PendingWrite) => (w.op === "update" || w.op === "merge") && w.transforms !== undefined && Object.keys(w.data ?? {}).length === 0;

/** The server could not be reached: fetch threw, as it does offline. */
/** What a query or an aggregation waits for, as the Data API takes it. */
const waits = ({ minVersion, minPositions, consistency }: AggregateOptions) => ({ minVersion, minPositions, consistency });

const startsStrong = (opts: ListenOptions) => (opts.consistency ? `&consistency=${opts.consistency}` : "");

const unreachable = (e: unknown) => !(e instanceof FlyerbaseError) && !(e instanceof SyntaxError);
/** A 504: the write may have committed; repeat it with its key to find out. */
const outcomeUnknown = (e: unknown) => e instanceof FlyerbaseError && e.status === 504;

function newKey(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") return crypto.randomUUID();
  // At least 32 characters: the Data API asks that of callers without a token.
  if (typeof crypto !== "undefined" && typeof crypto.getRandomValues === "function") {
    return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
  }
  let k = Date.now().toString(36) + "-";
  while (k.length < 40) k += Math.random().toString(36).slice(2);
  return k;
}

/** A Flyerbase database. */
export class Flyerbase {
  readonly url: string;
  readonly realtimeUrl: string;
  readonly cache?: Cache;
  private readonly token: TokenSource;
  private readonly fetchFn: typeof fetch;
  private readonly queueing: boolean;
  private readonly onWriteError?: (write: PendingWrite, error: FlyerbaseError) => void;
  private readonly waiters = new Map<number, { resolve(r: WriteResult): void; reject(e: unknown): void }>();
  private flushing?: Promise<void>;
  private retryTimer?: ReturnType<typeof setTimeout>;
  private retryDelay = 1000;
  private chain: Promise<void> = Promise.resolve();
  /** Writes in flight, oldest first; version is set once the server answers. */
  private locals: LocalWrite[] = [];
  private readonly watchers = new Set<Watcher>();

  constructor(opts: FlyerbaseOptions) {
    this.url = opts.url.replace(/\/+$/, "");
    this.realtimeUrl = (opts.realtimeUrl ?? opts.url).replace(/\/+$/, "");
    this.token = opts.token;
    this.fetchFn = opts.fetch ?? globalThis.fetch.bind(globalThis);
    this.cache = opts.cache;
    this.queueing = Boolean(opts.offlineWrites && opts.cache);
    this.onWriteError = opts.onWriteError;
    if (this.queueing) {
      const g = globalThis as { addEventListener?: (type: string, fn: () => void) => void };
      g.addEventListener?.("online", () => void this.flushPendingWrites());
      void this.flushPendingWrites(); // writes left from an earlier session
    }
  }

  /** The writes waiting for the server, oldest first. */
  async pendingWrites(): Promise<PendingWrite[]> {
    return (await this.cached((c) => c.pending())) ?? [];
  }

  /**
   * Sends queued writes now, in order. It stops at the first one the server
   * can't be reached for, and tries again later on its own.
   */
  flushPendingWrites(): Promise<void> {
    this.flushing ??= this.flush().finally(() => (this.flushing = undefined));
    return this.flushing;
  }

  private async flush(): Promise<void> {
    const c = this.cache;
    if (!c) return;
    const versions = new Map<string, number>(); // version each replayed write produced
    const failed = new Set<string>(); // paths whose earlier queued write was refused
    for (const w of await this.pendingWrites()) {
      const ifVersion =
        w.ifVersion === "previous"
          ? (versions.get(w.path) ?? (await this.cached((c) => c.getDoc(w.path)))?.version)
          : w.ifVersion;
      let r: WriteResult;
      try {
        // A write based on a refused one is refused too: what it built on
        // never reached the server.
        if (w.ifVersion === "previous" && failed.has(w.path)) {
          throw new FlyerbaseError(409, `${w.path}: based on a queued write that failed`);
        }
        r = await this.send({ ...w, ifVersion });
      } catch (e) {
        if (unreachable(e) || outcomeUnknown(e) || (e instanceof FlyerbaseError && e.throttled)) {
          this.scheduleRetry();
          return;
        }
        await this.cached((c) => c.removePending(w.seq!));
        versions.delete(w.path);
        failed.add(w.path);
        this.settle(w.seq!, undefined, e);
        if (e instanceof FlyerbaseError) this.onWriteError?.(w, e);
        // The local state assumed the write; read what the server has.
        await this.doc(w.path)
          .get({ source: "server" })
          .catch(() => undefined);
        continue;
      }
      versions.set(w.path, r.version);
      await this.applyToCache(answered(w, r), r.version);
      await this.cached((c) => c.removePending(w.seq!));
      if (onlyTransforms(w)) {
        // Others may have written since the state that the cache has: read theirs too.
        await this.doc(w.path)
          .get({ source: "server", minVersion: r.version })
          .catch(() => undefined);
      }
      this.settle(w.seq!, r);
    }
    this.retryDelay = 1000;
  }

  private settle(seq: number, r?: WriteResult, e?: unknown) {
    const w = this.waiters.get(seq);
    if (!w) return; // queued by an earlier session
    this.waiters.delete(seq);
    if (r) w.resolve(r);
    else w.reject(e);
  }

  private scheduleRetry() {
    if (this.retryTimer) return;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = undefined;
      void this.flushPendingWrites();
    }, this.retryDelay);
    (this.retryTimer as { unref?: () => void }).unref?.();
    this.retryDelay = Math.min(this.retryDelay * 2, 30_000);
  }

  /**
   * @internal A document write: sent now, or queued when offline. With
   * offlineWrites, writes are sent or queued one at a time, in the order
   * they were made, so a write never overtakes one queued before it.
   */
  write(w: PendingWrite & { ifVersion?: number }): Promise<WriteResult> {
    // Latency compensation: listeners see the write now, and keep seeing it
    // until their server state catches up with the version it produced.
    const [local] = this.show([w]);
    const p = this.sendWrite(w, () => (local.cached = true));
    p.then(
      (r) => this.shown([local], [r]),
      () => this.shown([local]),
    );
    return p;
  }

  /** @internal Lets listeners show writes before the server has them, all in one call. */
  show(writes: readonly PendingWrite[]): LocalWrite[] {
    const locals = writes.map((w): LocalWrite => ({ w: { ...w, data: w.data && structuredClone(w.data) } }));
    this.locals.push(...locals);
    this.notify(locals);
    return locals;
  }

  /** @internal What became of those writes: the server's answers, or none if it refused them. */
  shown(locals: readonly LocalWrite[], results?: readonly WriteResult[]): void {
    if (results) {
      for (const [i, l] of locals.entries()) {
        l.version = results[i].version;
        l.w = answered(l.w, results[i]);
      }
      this.prune();
    } else {
      this.locals = this.locals.filter((l) => !locals.includes(l));
    }
    this.notify(locals);
  }

  /**
   * @internal The snapshot a listener shows: its server state with this
   * client's unconfirmed writes to the document applied on top.
   */
  overlay(server: DocumentSnapshot, has?: ReadonlySet<LocalWrite>): DocumentSnapshot {
    let data = server.raw();
    let types = server.types;
    let pending = false;
    for (const l of this.locals) {
      if (has?.has(l)) continue;
      if (l.w.path !== server.path || (l.version !== undefined && l.version <= server.version)) continue;
      [data, types] = applyLocal(data, types, l.w);
      pending = true;
    }
    return pending ? new DocumentSnapshot(server.path, data, server.version, server.fromCache, true, types, this) : server;
  }

  /**
   * @internal This client's writes to documents that inScope accepts and
   * that a listener whose server state is as of readAt does not reflect yet.
   * has are those that its state has anyhow.
   */
  localWrites(inScope: (path: string) => boolean, readAt: number, has?: ReadonlySet<LocalWrite>): PendingWrite[] {
    return this.locals
      .filter((l) => !has?.has(l) && inScope(l.w.path) && (l.version === undefined || l.version > readAt))
      .map((l) => l.w);
  }

  /**
   * @internal What fn reads from the cache, for a listener that can't reach
   * the server, and the writes of this client that are in it already. It
   * waits for the writes before it, so that none is half in the cache.
   */
  async offline<T>(fn: (c: Cache) => Promise<T | undefined>): Promise<{ state: T; has: ReadonlySet<LocalWrite> } | undefined> {
    const read = this.chain.then(async () => {
      const state = await this.cached(fn);
      return state === undefined ? undefined : { state, has: new Set(this.locals.filter((l) => l.cached)) };
    });
    this.chain = read.then(() => undefined);
    return read;
  }

  /** @internal Registers a listener to re-render on local writes. */
  watch(w: Watcher): () => void {
    this.watchers.add(w);
    return () => {
      this.watchers.delete(w);
      this.prune();
    };
  }

  /** @internal Reads a document for the cache, in the background: what the cache has may be out of date. */
  reread(path: string, minVersion: number): void {
    if (!this.cache) return;
    this.stale.set(path, Math.max(minVersion, this.stale.get(path) ?? 0));
    // A batch can ask for hundreds: a few at a time.
    if (this.rereading < 4) void this.rereadAll();
  }
  private readonly stale = new Map<string, number>();
  private rereading = 0;
  private async rereadAll(): Promise<void> {
    this.rereading++;
    for (let next = this.stale.entries().next(); !next.done; next = this.stale.entries().next()) {
      const [path, minVersion] = next.value;
      this.stale.delete(path);
      await this.doc(path)
        .get({ source: "server", minVersion })
        .catch(() => undefined);
    }
    this.rereading--;
  }

  /** @internal Called by a listener when its server state moved. */
  serverMoved(): void {
    this.prune();
  }

  private notify(locals: readonly LocalWrite[]) {
    for (const w of this.watchers) if (locals.some((l) => w.shows(l.w.path))) w.local();
  }

  /** Drops confirmed writes every listener on their document has caught up with. */
  private prune() {
    this.locals = this.locals.filter((l) => {
      if (l.version === undefined) return true;
      for (const w of this.watchers) {
        const v = w.serverVersion(l.w.path);
        if (v !== undefined && v < l.version) return true;
      }
      return false;
    });
  }

  /** inCache is called once the cache has the write, be it sent or queued. */
  private sendWrite(w: PendingWrite & { ifVersion?: number }, inCache: () => void): Promise<WriteResult> {
    if (!this.queueing) return this.writeNow(w, inCache);
    // The chain waits until each write is sent or queued, not until a
    // queued write reaches the server.
    const step = this.chain.then(() => this.sendOrQueue(w, inCache));
    this.chain = step.then(
      () => undefined,
      () => undefined,
    );
    return step.then((s) => s.done);
  }

  private async sendOrQueue(w: PendingWrite & { ifVersion?: number }, inCache: () => void): Promise<{ done: Promise<WriteResult> }> {
    w = { ...w, key: w.key ?? newKey() };
    if ((await this.pendingWrites()).length > 0) return this.enqueueWrite(w, inCache);
    try {
      return { done: Promise.resolve(await this.writeNow(w, inCache)) };
    } catch (e) {
      if (unreachable(e) || outcomeUnknown(e)) return this.enqueueWrite(w, inCache);
      throw e;
    }
  }

  private async writeNow(w: PendingWrite & { ifVersion?: number }, inCache: () => void): Promise<WriteResult> {
    const r = await this.send(w);
    await this.confirmed(w, r, w.ifVersion);
    inCache();
    return r;
  }

  /** @internal Puts a write that the server has into the cache. basedOn is the version that it came right after, if that is known. */
  async confirmed(w: PendingWrite, r: WriteResult, basedOn: number | undefined): Promise<void> {
    if (!this.cache) return;
    const base = await this.cached((c) => c.getDoc(w.path));
    await this.applyToCache(answered(w, r), r.version);
    // The cache has the rest of the document as it was seen last. Others may have
    // written since, so read theirs too, unless a listener brings it.
    const partial = w.op === "update" || w.op === "merge";
    if (partial && base && basedOn !== base.version && ![...this.watchers].some((l) => l.holds(w.path))) this.reread(w.path, r.version);
  }

  /** Queues w and applies it to the cache; done settles when it is sent. */
  private async enqueueWrite(w: PendingWrite & { ifVersion?: number }, inCache: () => void): Promise<{ done: Promise<WriteResult> }> {
    const queued = await this.cached(async (c) => {
      const cur = await c.getDoc(w.path);
      let ifVersion: number | "previous" | undefined = w.ifVersion;
      if (ifVersion === undefined && w.op !== "create" && !onlyTransforms(w)) {
        if ((await c.pending()).some((p) => p.path === w.path)) ifVersion = "previous";
        else if (cur) ifVersion = cur.data ? cur.version : 0;
      }
      const added = await c.addPending({ ...w, data: w.data && structuredClone(w.data), ifVersion });
      // Show the write locally at the version it is based on.
      await this.applyToCache(w, cur?.version ?? 0);
      return added;
    });
    if (!queued) throw new Error("flyerbase: could not queue the write");
    inCache();
    const done = new Promise<WriteResult>((resolve, reject) => this.waiters.set(queued.seq!, { resolve, reject }));
    this.scheduleRetry();
    return { done };
  }

  private send(w: PendingWrite & { ifVersion?: number | "previous" }): Promise<WriteResult> {
    const doc = `/v1/documents/${encodePath(w.path)}`;
    const h: Record<string, string> = {
      ...(typeof w.ifVersion === "number" ? ifMatch({ ifVersion: w.ifVersion }) : {}),
      ...(w.key ? { "Idempotency-Key": w.key } : {}),
    };
    if (w.types || w.transforms || w.op === "merge") {
      // Single-document writes take plain JSON; any other goes as a batch of one.
      return this.request<CommitResult>("POST", "/v1/batch", { writes: [wireWrite(w)], ...(w.key && { idempotencyKey: w.key }) }).then((r) => r.writes[0]);
    }
    switch (w.op) {
      case "create":
        return this.request("POST", doc, w.data, h);
      case "set":
        return this.request("PUT", doc, w.data, h);
      case "update": {
        const mask = Object.keys(w.data ?? {}).join(",");
        return this.request("PATCH", `${doc}?updateMask=${encodeURIComponent(mask)}`, w.data, h);
      }
      case "delete":
        return this.request("DELETE", doc, undefined, h);
    }
  }

  /** The cache after w, at version. An update needs a cached copy to apply to. */
  private applyToCache(w: PendingWrite, version: number): Promise<void | undefined> {
    return this.cached(async (c) => {
      switch (w.op) {
        case "create":
        case "set": {
          const [data, types] = applyLocal(undefined, undefined, w);
          return c.putDocs([{ path: w.path, data, version, ...(types && { types }) }]);
        }
        case "update":
        case "merge": {
          const cur = await c.getDoc(w.path);
          if (cur?.data || (cur && w.op === "merge")) {
            const [data, types] = applyLocal(cur.data, cur.types, w);
            await c.putDocs([{ path: w.path, data, version, ...(types && { types }) }]);
          }
          return;
        }
        case "delete":
          return c.putDocs([{ path: w.path, version }]);
      }
    });
  }

  /**
   * @internal Runs a cache operation. The cache is best effort: a failing
   * IndexedDB (quota, private mode) must not fail the read or write.
   */
  async cached<T>(fn: (c: Cache) => Promise<T>): Promise<T | undefined> {
    if (!this.cache) return undefined;
    try {
      return await fn(this.cache);
    } catch {
      return undefined;
    }
  }

  doc(path: string): DocumentReference {
    const p = trimPath(path);
    if (p.split("/").length % 2 !== 0) throw new Error(`${path} is not a document path`);
    return new DocumentReference(this, p);
  }

  collection(path: string): CollectionReference {
    const p = trimPath(path);
    if (p.split("/").length % 2 !== 1) throw new Error(`${path} is not a collection path`);
    return new CollectionReference(this, p);
  }

  /**
   * A query over every collection whose last path segment is id, at any
   * depth, such as every "comments" collection under any post. Composite
   * indexes for it are declared with queryScope COLLECTION_GROUP.
   */
  collectionGroup(id: string): Query {
    if (!id || id.includes("/")) throw new Error(`${id} is not a collection group id`);
    return new Query(this, { collectionGroup: id });
  }

  /** A batch of writes that commit together or not at all. */
  batch(): WriteBatch {
    return new WriteBatch(this);
  }

  /**
   * Runs fn and commits its writes only if every document it read is still
   * at the version it read. On a conflict fn runs again, up to maxAttempts.
   */
  async runTransaction<T>(fn: (tx: Transaction) => Promise<T>, opts: { maxAttempts?: number } = {}): Promise<T> {
    const attempts = opts.maxAttempts ?? 5;
    // The versions conflicts reported: the next attempt reads at least
    // these, so it does not read a projection that has not applied the
    // write it lost to and lose again.
    const floors = new Map<string, number>();
    for (let i = 1; ; i++) {
      const tx = new Transaction(this, floors);
      let ran = false;
      try {
        const out = await fn(tx);
        ran = true;
        await tx.commit();
        return out;
      } catch (e) {
        // An error from fn ends the transaction, unless it is a conflict from
        // check(), or a retry's read that the projection had not caught up
        // for: nothing was written.
        const again = ran ? e instanceof FlyerbaseError && e.conflict : tx.retry !== undefined && e === tx.retry;
        if (!(e instanceof FlyerbaseError) || !again || i >= attempts) throw e;
        if (e.conflictAt) floors.set(e.conflictAt.path, Math.max(floors.get(e.conflictAt.path) ?? 0, e.conflictAt.version));
        await sleep(Math.min(50 * 2 ** i, 1000) * Math.random());
      }
    }
  }

  /**
   * Flags from the Config API for this caller, read over OFREP at
   * {url}/ofrep/ with the client's token. Each call returns a new
   * RemoteConfig; keep one per page.
   */
  remoteConfig(opts?: RemoteConfigOptions): RemoteConfig {
    return new RemoteConfig(
      {
        url: this.url,
        fetcher: this.fetchFn,
        headers: (extra) => this.headers(extra),
        error: (status, message) => new FlyerbaseError(status, message),
      },
      opts,
    );
  }

  /**
   * A Storage bucket at {url}/v1/buckets/{name}/objects, using this client's
   * token and fetch. Files are never cached or queued offline.
   */
  bucket(name: string): BucketReference {
    return new BucketReference(
      {
        url: this.url,
        fetcher: this.fetchFn,
        headers: (extra) => this.headers(extra),
        error: (status, message) => new FlyerbaseError(status, message),
      },
      name,
    );
  }

  /**
   * Enqueues a task on a task queue at {url}/v1/queues/{queue}/tasks, using
   * this client's token and fetch. Sent once; never queued offline or retried
   * automatically. Supplying an id makes retries by the app safe.
   */
  async enqueue(queue: string, task: TaskOptions): Promise<TaskResult> {
    if (typeof queue !== "string" || queue === "" || queue === "." || queue === "..") {
      throw new Error("enqueue: queue name must be a non-empty name other than . or ..");
    }
    if (!task || typeof task !== "object" || !("data" in task) || task.data === undefined) {
      throw new Error("enqueue: task.data is required");
    }
    const hasAt = task.at !== undefined;
    const hasDelay = task.delaySeconds !== undefined;
    if (hasAt && hasDelay) {
      throw new Error("enqueue: specify at or delaySeconds, not both");
    }
    const maxDelaySeconds = 30 * 24 * 60 * 60;
    const body: Record<string, unknown> = { data: task.data };
    if (task.id !== undefined) {
      body.id = task.id;
    }
    if (hasAt) {
      if (!(task.at instanceof Date) || Number.isNaN(task.at.getTime())) {
        throw new Error("enqueue: at must be a valid Date");
      }
      if (task.at.getTime() - Date.now() > maxDelaySeconds * 1000) {
        throw new Error("enqueue: at cannot be more than 30 days ahead");
      }
      body.scheduleTime = task.at.toISOString();
    }
    if (hasDelay) {
      if (typeof task.delaySeconds !== "number" || !Number.isInteger(task.delaySeconds) || task.delaySeconds < 0 || task.delaySeconds > maxDelaySeconds) {
        throw new Error("enqueue: delaySeconds must be a whole number from 0 to 2592000");
      }
      body.scheduleDelaySeconds = task.delaySeconds;
    }
    const res = await this.request<{ id?: unknown; at?: unknown; duplicate?: unknown; pending?: unknown }>(
      "POST",
      `/v1/queues/${encodeURIComponent(queue)}/tasks`,
      body,
    );
    if (!res || typeof res !== "object" || typeof res.id !== "string" || res.id === "") {
      throw new Error("enqueue: response did not include a task id");
    }
    let at: Date | undefined;
    if (res.at !== undefined && res.at !== null) {
      if (typeof res.at !== "string") {
        throw new Error("enqueue: response contained an invalid schedule time");
      }
      const parsed = new Date(res.at);
      if (Number.isNaN(parsed.getTime())) {
        throw new Error("enqueue: response contained an invalid schedule time");
      }
      at = parsed;
    }
    return {
      id: res.id,
      at,
      duplicate: Boolean(res.duplicate),
      pending: Boolean(res.pending),
    };
  }

  /** @internal */
  async headers(extra?: Record<string, string>): Promise<Record<string, string>> {
    const h: Record<string, string> = { ...extra };
    const t = typeof this.token === "function" ? await this.token() : this.token;
    if (t) h["Authorization"] = `Bearer ${t}`;
    return h;
  }

  /** @internal */
  async request<T>(method: string, path: string, body?: unknown, extra?: Record<string, string>): Promise<T> {
    const headers = await this.headers(body === undefined ? extra : { "Content-Type": "application/json", ...extra });
    const res = await this.fetchFn(this.url + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await res.text();
    let json;
    try {
      json = text ? JSON.parse(text) : undefined;
    } catch (e) {
      if (res.ok) throw e; // the gateway's own errors, such as a 429, aren't JSON
    }
    if (!res.ok) {
      const at = typeof json?.path === "string" && typeof json?.version === "number" ? { path: json.path, version: json.version } : undefined;
      throw new FlyerbaseError(res.status, json?.error ?? res.statusText, at, retryAfter(res));
    }
    return json as T;
  }

  /** @internal */
  get fetcher(): typeof fetch {
    return this.fetchFn;
  }
}

export class DocumentReference<T = Data> {
  constructor(
    readonly db: Flyerbase,
    readonly path: string,
  ) {}
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  /** @internal What refEqual() and queryEqual() compare. */
  identity(): Identity {
    return { stores: [this.db], key: `doc ${this.path}` };
  }
  get parent(): CollectionReference<T> {
    return new CollectionReference<T>(this.db, this.path.slice(0, this.path.lastIndexOf("/")));
  }
  /** The same document with an app's own objects for data, as Firebase's withConverter; null takes the converter away. */
  withConverter<U>(converter: Converter<U>): DocumentReference<U>;
  withConverter(converter: null): DocumentReference;
  withConverter<U>(converter: Converter<U> | null): DocumentReference<U> {
    return typedDocument(this, converter) as unknown as DocumentReference<U>;
  }
  /** A collection under the document, such as a post's comments. */
  collection(path: string): CollectionReference {
    return this.db.collection(`${this.path}/${trimPath(path)}`);
  }

  /**
   * Reads the document. minVersion waits until the projection has caught
   * up with that version, for reading your own writes; consistency
   * "strong" sees everybody's. With a cache, a
   * read that can't reach the server returns the cached state, marked
   * fromCache; source picks the server or the cache explicitly.
   */
  async get(opts: GetOptions = {}): Promise<DocumentSnapshot<T>> {
    const source = opts.source ?? "default";
    if (source === "cache") return this.fromCache();
    const params = new URLSearchParams();
    if (opts.minVersion) params.set("minVersion", String(opts.minVersion));
    if (opts.consistency) params.set("consistency", opts.consistency);
    const q = params.size > 0 ? `?${params}` : "";
    let snap: DocumentSnapshot<Data>;
    try {
      snap = toSnapshot(await this.db.request<DocJSON>("GET", `/v1/documents/${encodePath(this.path)}${q}`), this.db);
    } catch (e) {
      if (e instanceof FlyerbaseError && e.status === 404) {
        snap = new DocumentSnapshot(this.path, undefined, 0, false, false, undefined, this.db);
      } else {
        if (source === "default" && opts.consistency !== "strong" && this.db.cache && unreachable(e)) {
          const c = await this.db.cached((c) => c.getDoc(this.path));
          if (c) return cachedSnapshot(c, this.db) as DocumentSnapshot<T>;
        }
        throw e;
      }
    }
    await this.db.cached(async (c) => {
      if (snap.exists) return c.putDocs([toCached(snap)]);
      // A 404 carries no version: record the document as missing at the
      // version already cached, so it replaces that state.
      const cur = await c.getDoc(this.path);
      return c.putDocs([{ path: this.path, version: cur?.version ?? 0 }]);
    });
    return snap as DocumentSnapshot<T>;
  }

  private async fromCache(): Promise<DocumentSnapshot<T>> {
    if (!this.db.cache) throw new Error("source cache needs a cache in FlyerbaseOptions");
    const c = await this.db.cached((c) => c.getDoc(this.path));
    if (!c) throw new FlyerbaseError(404, `${this.path} is not in the cache`);
    return cachedSnapshot(c, this.db) as DocumentSnapshot<T>;
  }

  /**
   * Creates the document; fails with 409 if it exists. With offlineWrites,
   * this and the other writes resolve once the server has the write.
   */
  create(data: WithFieldValue<T>): Promise<WriteResult> {
    return this.db.write({ path: this.path, ...encodeWrite("create", data as Data) });
  }

  /** Writes the whole document, creating it if needed; with merge, only the fields that the data has. */
  set(data: WithFieldValue<T>): Promise<WriteResult>;
  set(data: PartialWithFieldValue<T>, opts: SetOptions | undefined): Promise<WriteResult>;
  set(data: PartialWithFieldValue<T>, opts: SetOptions = {}): Promise<WriteResult> {
    return this.db.write({ path: this.path, ...encodeSet(data as Data, opts), ifVersion: opts.ifVersion });
  }

  /** Changes the given fields (dotted paths allowed); the document must exist. */
  update(fields: Data, opts: WriteOptions = {}): Promise<WriteResult> {
    return this.db.write({ path: this.path, ...encodeWrite("update", fields), ifVersion: opts.ifVersion });
  }

  delete(opts: WriteOptions = {}): Promise<WriteResult> {
    return this.db.write({ op: "delete", path: this.path, ifVersion: opts.ifVersion });
  }

  /**
   * Listens to the document. The first call has the current state. This
   * client's own writes show at once, with hasPendingWrites, before the
   * server confirms them (latency compensation); a refused write is rolled
   * back. A call comes when the data changes; with includeMetadataChanges,
   * also when only the version or hasPendingWrites does.
   */
  onSnapshot(
    next: (snap: DocumentSnapshot<T>) => void,
    error?: (e: Error) => void,
    opts: ListenOptions = {},
  ): Unsubscribe {
    const gone = (version: number) => new DocumentSnapshot(this.path, undefined, version, false, false, undefined, this.db);
    let current = gone(0);
    let ready = false;
    let has: ReadonlySet<LocalWrite> | undefined; // the local writes in current, while that is the cache's
    let stopped = false;
    let shown: string | undefined;
    // Emits the server state with local writes on top, skipping a repeat.
    const emit = () => {
      const snap = this.db.overlay(current, has);
      const key = snapshotKey(snap, opts.includeMetadataChanges === true);
      if (key === shown) return;
      shown = key;
      next(snap as DocumentSnapshot<T>);
    };
    const unwatch = this.db.watch({
      shows: (path) => path === this.path,
      local: () => ready && emit(),
      serverVersion: (path) => (path === this.path && ready ? current.version : undefined),
      holds: (path) => path === this.path,
    });
    const stop = listen(this.db, `doc=${encodeURIComponent(this.path)}${startsStrong(opts)}`, {
      snapshot: (docs, readAt) => {
        current = docs[0] ?? gone(readAt);
        ready = true;
        has = undefined;
        void this.db.cached((c) => c.putDocs([toCached(current)]));
        this.db.serverMoved();
        emit();
      },
      change: (c, _seq, _i, more) => {
        if (more) return;
        current = c.type === "removed" ? gone(c.doc.version) : c.doc;
        void this.db.cached((cache) => cache.putDocs([toCached(current)]));
        this.db.serverMoved();
        emit();
      },
      offline: async () => {
        if (ready || opts.consistency === "strong") return;
        const c = await this.db.offline(async (c) => {
          const d = await c.getDoc(this.path);
          return d && cachedSnapshot(d, this.db, (await c.pending()).some((w) => w.path === this.path));
        });
        if (!c || ready || stopped) return;
        current = c.state;
        has = c.has;
        ready = true;
        emit();
      },
      error,
    });
    return () => {
      stopped = true;
      unwatch();
      stop();
    };
  }
}

/** A document that a query begins or ends at, such as one of a QuerySnapshot's docs. */
export interface CursorDocument {
  readonly path: string;
  data(): unknown;
}

/** What a query asks beside the Data API's own form of it. */
interface Window {
  /** The document it begins or ends at. */
  cursor?: { at: "startAt" | "startAfter" | "endAt" | "endBefore"; doc: CursorDocument };
  /** Whether its limit keeps the last matches. */
  last?: boolean;
}

export class Query<T = Data> {
  constructor(
    readonly db: Flyerbase,
    protected readonly q: QueryJSON,
    private readonly window: Window = {},
  ) {}

  /** @internal What refEqual() and queryEqual() compare. */
  identity(): Identity {
    return { stores: [this.db], key: canonicalJSON([this.q, this.window.last === true, this.window.cursor && [this.window.cursor.at, cursorKey(this.window.cursor.doc)]]) };
  }

  private with(q: Partial<QueryJSON>, window: Window = {}): Query<T> {
    return new Query<T>(this.db, { ...this.q, ...q }, { ...this.window, ...window });
  }

  /**
   * The query as the Data API takes it. That has no end and no last matches: both
   * are the first ones of the order turned round, and turned is true then.
   */
  private sent(): { q: QueryJSON; turned: boolean } {
    const { cursor, last } = this.window;
    const ends = cursor?.at === "endAt" || cursor?.at === "endBefore";
    if (last && !this.q.orderBy?.length) throw new FlyerbaseError(400, "limitToLast() needs an orderBy()");
    if (last && !ends && (cursor || this.q.startAt || this.q.startAfter)) {
      throw new FlyerbaseError(400, "limitToLast() goes with endAt() or endBefore(), not with startAt() or startAfter()");
    }
    if (ends && !last && this.q.limit !== undefined) {
      throw new FlyerbaseError(400, "endAt() and endBefore() go with limitToLast(), not with limit()");
    }
    const turned = last === true || ends;
    const q: QueryJSON = turned ? { ...this.q, orderBy: reversed(this.q) } : this.q;
    if (!cursor) return { q, turned };
    const doc = cursor.doc instanceof DocumentSnapshot ? { data: cursor.doc.raw(), types: cursor.doc.types } : encoded(plainSnapshot(cursor.doc).data() as Data | undefined);
    if (!doc.data) throw new FlyerbaseError(400, `${cursor.at}(): there is no document ${cursor.doc.path}`);
    let token: string;
    try {
      token = cursorAt(q, cursor.doc.path, doc.data, doc.types);
    } catch (e) {
      throw new FlyerbaseError(400, `${cursor.at}(): ${(e as Error).message}`);
    }
    return { q: { ...q, [cursor.at === "startAt" || cursor.at === "endAt" ? "startAt" : "startAfter"]: token }, turned };
  }

  /** Adds a filter: a field, operator and value, or one from or(), and() or filter(). */
  /** The same query with an app's own objects for data, as Firebase's withConverter; null takes the converter away. */
  withConverter<U>(converter: Converter<U>): Query<U>;
  withConverter(converter: null): Query;
  withConverter<U>(converter: Converter<U> | null): Query<U> {
    return typedQuery(this, converter) as unknown as Query<U>;
  }
  where(field: string, op: WhereOp, value: unknown): Query<T>;
  where(f: FilterShape): Query<T>;
  where(f: string | FilterShape, op?: WhereOp, value?: unknown): Query<T> {
    refuseUndefined(typeof f === "string" ? { field: f, op: op!, value } : f);
    const next = typeof f === "string" ? { field: f, op: op!, ...encodeFilterValue(value, isRef) } : encodeFilter(f);
    return this.with({ where: [...(this.q.where ?? []), next] });
  }
  orderBy(field: string, direction: "asc" | "desc" = "asc"): Query<T> {
    return this.with({ orderBy: [...(this.q.orderBy ?? []), { field, direction }] });
  }
  /** At most the first n matches. Without a limit, get() and onSnapshot() have every match. */
  limit(n: number): Query<T> {
    if (!Number.isInteger(n) || n < 1) throw new FlyerbaseError(400, `limit() needs a whole number above 0, not ${n}`);
    return this.with({ limit: n }, { last: false });
  }
  /** At most the last n matches, in the query's order, such as the newest messages of a chat. Needs an orderBy(). */
  limitToLast(n: number): Query<T> {
    if (!Number.isInteger(n) || n < 1) throw new FlyerbaseError(400, `limitToLast() needs a whole number above 0, not ${n}`);
    return this.with({ limit: n }, { last: true });
  }
  /** Continues after a page: pass a QuerySnapshot's nextCursor, or the last document that you have. */
  startAfter(cursor: string | CursorDocument): Query<T> {
    if (typeof cursor !== "object") return this.with({ startAt: undefined, startAfter: cursor }, { cursor: undefined });
    return this.with({ startAt: undefined, startAfter: undefined }, { cursor: { at: "startAfter", doc: cursor } });
  }
  startAt(cursor: string | CursorDocument): Query<T> {
    if (typeof cursor !== "object") return this.with({ startAfter: undefined, startAt: cursor }, { cursor: undefined });
    return this.with({ startAt: undefined, startAfter: undefined }, { cursor: { at: "startAt", doc: cursor } });
  }
  /** Only the matches before a document: with limitToLast(), the page before the one that begins with it. */
  endBefore(doc: CursorDocument): Query<T> {
    return this.with({ startAt: undefined, startAfter: undefined }, { cursor: { at: "endBefore", doc } });
  }
  /** Only the matches up to a document, and that one. */
  endAt(doc: CursorDocument): Query<T> {
    return this.with({ startAt: undefined, startAfter: undefined }, { cursor: { at: "endAt", doc } });
  }

  /**
   * Computes aggregations over the matching documents in the database
   * (POST /v1/aggregate), without reading them: the query's limit, if set,
   * aggregates only its first that many, and may be above 1000.
   */
  async aggregate<T extends Record<string, AggregateField>>(spec: T, opts: AggregateOptions = {}): Promise<AggregateSnapshot<T>> {
    const aggregations = Object.entries(spec).map(([alias, a]) => ({ alias, ...a }));
    const res = (await this.db.request("POST", "/v1/aggregate", { ...this.sent().q, aggregations, ...waits(opts) })) as {
      result: Record<string, number | string | null>;
      readAt: number;
      positions?: number[];
      omittedRules?: string[];
    };
    // JSON has no NaN or infinities: the Data API spells them as strings.
    const data = Object.fromEntries(Object.entries(res.result).map(([k, v]) => [k, typeof v === "string" ? Number(v) : v]));
    return { data: data as AggregateSnapshot<T>["data"], readAt: res.readAt, ...(res.positions && { positions: res.positions }), ...(res.omittedRules && { omittedRules: res.omittedRules }) };
  }

  /** The number of matching documents, counted in the database. */
  async count(opts: AggregateOptions & { upTo?: number } = {}): Promise<number> {
    const snap = await this.aggregate({ count: count({ upTo: opts.upTo }) }, opts);
    return snap.data.count;
  }

  /** The query as the Data API takes it. One with limitToLast() or an end has its order turned round there. */
  toJSON(): QueryJSON {
    return structuredClone(this.sent().q);
  }

  /**
   * Runs the query. Without a limit it reads every match, as Firestore does,
   * and rules see no context.limit. More than 1000 documents come in pages,
   * each at least as new as the one before, not all from one moment. A
   * full page of a query with a limit has a nextCursor. With a cache, a query that can't reach the server
   * returns the documents it returned last time, each in its latest cached
   * state, marked fromCache. A cached document is not checked against the
   * query again, so one that changed since may no longer match.
   */
  async get(opts: QueryGetOptions = {}): Promise<QuerySnapshot<T>> {
    const source = opts.source ?? "default";
    const { q, turned } = this.sent();
    const key = JSON.stringify(q);
    if (source === "cache") {
      if (!this.db.cache) throw new Error("source cache needs a cache in FlyerbaseOptions");
      const snap = await this.fromCache(key, turned);
      if (!snap) throw new FlyerbaseError(404, "query is not in the cache");
      return snap;
    }
    let res: QueryPage;
    try {
      res = await this.read(q, opts);
    } catch (e) {
      if (source === "default" && opts.consistency !== "strong" && this.db.cache && unreachable(e)) {
        const snap = await this.fromCache(key, turned);
        if (snap) return snap;
      }
      throw e;
    }
    const docs = res.documents.map((d) => toSnapshot(d, this.db));
    await this.db.cached(async (c) => {
      await c.putDocs(docs.map(toCached));
      await c.putQuery(key, { paths: res.documents.map((d) => d.path), readAt: res.readAt });
    });
    if (turned) docs.reverse();
    return new QuerySnapshot(
      docs,
      res.readAt,
      allAdded(docs),
      turned ? undefined : res.nextCursor,
      false,
      res.positions,
    ) as QuerySnapshot<T>;
  }

  /** The query's documents, in pages when it asks for more than one holds. */
  private async read(q: QueryJSON, opts: QueryGetOptions): Promise<QueryPage> {
    const { limit } = q;
    if (limit !== undefined && limit <= MAX_PAGE) return this.db.request("POST", "/v1/query", { ...q, ...waits(opts) });
    const docs = new Map<string, DocJSON>();
    let first: QueryPage | undefined;
    let from: Partial<QueryJSON> = {};
    let wait = waits(opts);
    for (;;) {
      const n = Math.min(MAX_PAGE, (limit ?? Infinity) - docs.size);
      const page: QueryPage = await this.db.request("POST", "/v1/query", { ...q, ...from, limit: n, whole: { limit }, ...wait });
      first ??= page;
      // A document that moved between two pages can be in both.
      for (const d of page.documents) if (!docs.has(d.path)) docs.set(d.path, d);
      const full = limit !== undefined && docs.size >= limit;
      if (!page.nextCursor || full) {
        return { ...first, documents: [...docs.values()], nextCursor: full ? page.nextCursor : undefined };
      }
      from = { startAt: undefined, startAfter: page.nextCursor };
      wait = { ...wait, ...(page.positions ? { minPositions: page.positions } : { minVersion: page.readAt }) };
    }
  }

  private async fromCache(key: string, turned: boolean): Promise<QuerySnapshot<T> | undefined> {
    const s = await this.db.cached((c) => this.remembered(c, JSON.parse(key) as QueryJSON));
    if (!s) return undefined;
    const docs = turned ? s.docs.reverse() : s.docs;
    return new QuerySnapshot(docs, s.readAt, allAdded(docs), undefined, true) as QuerySnapshot<T>;
  }

  /**
   * What the cache has for q as it is sent: the documents that it found last
   * time, each as it was seen last. Those that have a queued write, new ones
   * too, are matched against q again.
   */
  private async remembered(c: Cache, q: QueryJSON): Promise<{ docs: DocumentSnapshot[]; readAt: number } | undefined> {
    const last = await c.getQuery(JSON.stringify(q));
    if (!last) return undefined;
    const queued = new Set(q.startAt || q.startAfter ? [] : (await c.pending()).map((w) => w.path).filter((p) => inScope(q, p)));
    const read = async (paths: Iterable<string>) => {
      const docs: DocumentSnapshot[] = [];
      for (const p of paths) {
        const d = await c.getDoc(p);
        if (d?.data && (!queued.has(p) || matches(q, p, d.data, d.types))) docs.push(cachedSnapshot(d, this.db, queued.has(p)));
      }
      return docs;
    };
    const docs = await read(new Set([...last.paths, ...queued]));
    const sorted = queued.size > 0 ? inOrder(q, docs) : docs;
    // Only the server knows where a list or a map goes: leave new documents out then.
    return { docs: sorted ? sorted.slice(0, q.limit) : await read(last.paths), readAt: last.readAt };
  }

  /**
   * Listens to the query. The gateway keeps the query's limit window: a
   * document that falls out of it arrives as removed, the next one as added.
   * Without a limit it follows every match, as Firestore does. The gateway
   * refuses more than it keeps for one listener (10,000 unless it is
   * configured otherwise).
   *
   * This client's own writes show at once (latency compensation): the query
   * is evaluated in the client, so a written document enters, leaves or
   * moves in the window before the server confirms it, with
   * hasPendingWrites. When the window is full, a document that would sort
   * after its last server document is left out until the server says what
   * comes before it. Queries that begin or end at a document wait for
   * the server. A call comes when the documents or their data change; with
   * includeMetadataChanges, also when only versions or hasPendingWrites do.
   */
  onSnapshot(
    next: (snap: QuerySnapshot<T>) => void,
    error?: (e: Error) => void,
    opts: ListenOptions = {},
  ): Unsubscribe {
    let docs: DocumentSnapshot[] = [];
    let pending: { change: WireChange; newIndex: number }[] = [];
    let ready = false;
    let readAt = 0;
    let has: ReadonlySet<LocalWrite> | undefined; // the local writes in docs, while those are the cache's
    let stopped = false;
    let shown: DocumentSnapshot[] = [];
    let shownKey: string | undefined;
    const meta = opts.includeMetadataChanges === true;
    const { q, turned } = this.sent();
    const compensate = !q.startAt && !q.startAfter;
    const scoped = (path: string) => inScope(q, path);

    /** The server window with this client's unconfirmed writes applied. */
    const view = (): DocumentSnapshot[] => {
      const local = compensate ? this.db.localWrites(scoped, readAt, has) : [];
      if (local.length === 0) return docs;
      const server = new Map(docs.map((d) => [d.path, d]));
      const touched = [...new Set(local.map((w) => w.path))];
      const out = docs.filter((d) => !touched.includes(d.path));
      for (const path of touched) {
        const base = server.get(path);
        let known = base !== undefined;
        let data = base?.raw();
        let types = base?.types;
        for (const w of local) {
          if (w.path !== path) continue;
          if ((w.op === "update" || w.op === "merge") && !known) continue; // can't apply to a document not seen
          [data, types] = applyLocal(data, types, w);
          known = true;
        }
        if (known && matches(q, path, data, types)) out.push(new DocumentSnapshot(path, data, base?.version ?? 0, has !== undefined, true, types, this.db));
      }
      if (!inOrder(q, out)) return docs; // array or object order values: wait for the server
      const cmp = (a: DocumentSnapshot, b: DocumentSnapshot) => compare(q, a.path, a.raw()!, b.path, b.raw()!, a.types, b.types) ?? 0;
      const limit = q.limit ?? Infinity;
      if (docs.length >= limit) {
        // Past the last server document, the server may know documents
        // this client doesn't: leave those positions to it.
        const last = docs[docs.length - 1];
        return out.filter((d) => d === last || cmp(d, last) <= 0).slice(0, limit);
      }
      return out.slice(0, limit);
    };

    const emit = () => {
      const v = turned ? view().slice().reverse() : view();
      const key = canonicalJSON([meta && has !== undefined, v.map((d) => (meta ? [d.path, d.version, d.hasPendingWrites, d.raw(), d.types] : [d.path, d.raw(), d.types]))]);
      if (key === shownKey) return;
      // From what the app was shown, not from what the server sent: a local
      // write may have taken a document out, or put it in, before.
      const changes = diff(shown, v, meta);
      shown = v;
      shownKey = key;
      next(new QuerySnapshot(v.slice(), readAt, changes, undefined, has !== undefined) as QuerySnapshot<T>);
    };

    const unwatch = this.db.watch({
      shows: scoped,
      local: () => ready && emit(),
      serverVersion: (path) => (ready && scoped(path) ? readAt : undefined),
      holds: (path) => docs.some((d) => d.path === path),
    });
    const stop = listen(this.db, `query=${encodeURIComponent(JSON.stringify(q))}${q.limit === undefined || q.limit > MAX_PAGE ? "&documents=all" : ""}${startsStrong(opts)}`, {
      snapshot: (d, at) => {
        docs = d;
        pending = [];
        void this.db.cached(async (c) => {
          await c.putDocs(d.map(toCached));
          await c.putQuery(JSON.stringify(q), { paths: d.map((x) => x.path), readAt: at });
        });
        ready = true;
        has = undefined;
        readAt = at;
        this.db.serverMoved();
        emit();
      },
      change: (c, at, newIndex, more) => {
        pending.push({ change: c, newIndex });
        if (more) return;
        // Apply the event's changes together: take every changed document
        // out, then insert the others at their new positions in order.
        const changed = new Set(pending.map((p) => p.change.doc.path));
        const before = new Map(docs.map((d) => [d.path, d]));
        docs = docs.filter((d) => !changed.has(d.path));
        for (const p of pending.filter((p) => p.change.type !== "removed").sort((a, b) => a.newIndex - b.newIndex)) {
          docs.splice(p.newIndex, 0, p.change.doc);
        }
        const changes = pending.map((p) => p.change);
        pending = [];
        const window = docs.slice();
        void this.db.cached(async (c) => {
          await c.putDocs(changes.filter((ch) => ch.type !== "removed").map((ch) => toCached(ch.doc)));
          await c.putQuery(JSON.stringify(q), { paths: window.map((x) => x.path), readAt: at });
        });
        // A document that left the list may be deleted, or only not match any more: the cache
        // needs to know which. One that others pushed out of a full window is as it was.
        for (const { type, doc } of changes) {
          const was = before.get(doc.path);
          const pushedOut = was && window.length === q.limit && changes.some((ch) => ch.type !== "removed" && compare(q, ch.doc.path, ch.doc.raw()!, was.path, was.raw()!, ch.doc.types, was.types) === -1);
          if (type === "removed" && !pushedOut) this.db.reread(doc.path, doc.version);
        }
        readAt = at;
        this.db.serverMoved();
        emit();
      },
      sync: (seq) => {
        if (seq <= readAt) return;
        readAt = seq;
        this.db.serverMoved();
        emit();
      },
      offline: async () => {
        if (opts.consistency === "strong") return;
        const c = await this.db.offline((c) => this.remembered(c, q));
        if (!c || ready || stopped) return;
        ({ docs, readAt } = c.state);
        has = c.has;
        ready = true;
        emit();
      },
      error,
    });
    return () => {
      stopped = true;
      unwatch();
      stop();
    };
  }
}

export class CollectionReference<T = Data> extends Query<T> {
  constructor(
    db: Flyerbase,
    readonly path: string,
  ) {
    super(db, { collection: path });
  }
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  /** The document that the collection is under; null at the top. */
  get parent(): DocumentReference | null {
    const end = this.path.lastIndexOf("/");
    return end < 0 ? null : new DocumentReference(this.db, this.path.slice(0, end));
  }
  /** The same collection with an app's own objects for data, as Firebase's withConverter; null takes the converter away. */
  override withConverter<U>(converter: Converter<U>): CollectionReference<U>;
  override withConverter(converter: null): CollectionReference;
  override withConverter<U>(converter: Converter<U> | null): CollectionReference<U> {
    return typedQuery(this, converter) as unknown as CollectionReference<U>;
  }
  /** Writes a new document with a name of its own, and gives its reference. */
  async add(data: WithFieldValue<T>): Promise<DocumentReference<T>> {
    const ref = this.doc();
    await ref.create(data);
    return ref;
  }
  doc(id?: string): DocumentReference<T> {
    return new DocumentReference<T>(this.db, `${this.path}/${id ?? newId()}`);
  }

  /**
   * Finds the documents closest in meaning to text, closest first, from the
   * collection's vector index (semantic memory). Each one has passed the
   * list rule, so the caller sees only what it may read. The index follows
   * the log on its own, so a document written moments ago may not be found
   * yet; minVersion waits for the projection, like a query.
   */
  async search(text: string, opts: SearchOptions = {}): Promise<SearchResult> {
    const res = await this.db.request<{ documents: (DocJSON & { distance: number })[]; model: string }>(
      "POST",
      "/v1/search",
      { collection: this.path, text, limit: opts.limit, minVersion: opts.minVersion },
    );
    return {
      hits: res.documents.map((d) => ({ doc: toSnapshot(d, this.db), distance: d.distance })),
      model: res.model,
    };
  }
}

export interface SearchOptions {
  /** At most 50; the server's default is 10. */
  limit?: number;
  minVersion?: number;
}

export interface SearchHit {
  doc: DocumentSnapshot;
  /** Cosine distance: 0 is the same direction, 2 the opposite. */
  distance: number;
}

export interface SearchResult {
  hits: SearchHit[];
  /** The embedding Model of the index that answered. */
  model: string;
}

interface BatchWriteJSON {
  op: PendingWrite["op"];
  path: string;
  data?: Data;
  updateMask?: string[];
  types?: TypeMap;
  transforms?: Omit<Transform, "result">[];
  ifVersion?: number;
}

export interface CommitResult {
  transactionId: string;
  writes: WriteResult[];
}

/** What one batch or transaction may hold; the Data API refuses more (400). */
export const transactionLimits = { reads: 500, writes: 500 } as const;

/** A document that a batch or transaction reads or writes: a DocumentReference, whose data is a T. */
export interface DocumentTarget<T> {
  readonly path: string;
  get(): Promise<{ data(): T | undefined }>;
}

export class WriteBatch {
  protected writes: (PendingWrite & { ifVersion?: number })[] = [];
  constructor(protected readonly db: Flyerbase) {}

  create<T>(ref: DocumentTarget<T>, data: WithFieldValue<T>): this {
    this.writes.push({ path: ref.path, ...encodeWrite("create", plainData(ref, data)) });
    return this;
  }
  set<T>(ref: DocumentTarget<T>, data: WithFieldValue<T>): this;
  set<T>(ref: DocumentTarget<T>, data: PartialWithFieldValue<T>, opts: SetOptions | undefined): this;
  set<T>(ref: DocumentTarget<T>, data: PartialWithFieldValue<T>, opts: SetOptions = {}): this {
    this.writes.push({ path: ref.path, ...encodeSet(plainData(ref, data, opts), opts), ifVersion: opts.ifVersion });
    return this;
  }
  update<T>(ref: DocumentTarget<T>, fields: Data, opts: WriteOptions = {}): this {
    this.writes.push({ path: ref.path, ...encodeWrite("update", fields), ifVersion: opts.ifVersion });
    return this;
  }
  delete<T>(ref: DocumentTarget<T>, opts: WriteOptions = {}): this {
    this.writes.push({ op: "delete", path: ref.path, ifVersion: opts.ifVersion });
    return this;
  }
  /** Sends the writes. Listeners show them at once, and take them back if the batch is refused. */
  commit(): Promise<CommitResult> {
    return this.send("/v1/batch", {}, this.db.show(this.writes));
  }
  /** seen has the versions that the documents are known to have had before. */
  protected async send(to: string, body: object, locals: readonly LocalWrite[], seen?: ReadonlyMap<string, number>): Promise<CommitResult> {
    const writes = this.writes.slice();
    let res: CommitResult;
    try {
      res = await this.db.request<CommitResult>("POST", to, { ...body, writes: writes.map(wireWrite) });
    } catch (e) {
      this.db.shown(locals);
      throw e;
    }
    this.db.shown(locals, res.writes);
    if (this.db.cache) {
      // All at once, but one after the other for the same document.
      const done = new Map<string, Promise<void>>();
      for (const [i, w] of writes.entries()) {
        const before = done.get(w.path) ?? Promise.resolve();
        done.set(
          w.path,
          before.then(async () => {
            await this.db.confirmed(w, res.writes[i], w.ifVersion ?? seen?.get(w.path));
            if (locals[i]) locals[i].cached = true;
          }),
        );
      }
      await Promise.all(done.values());
    }
    return res;
  }
}

/**
 * A transaction: reads record the version they saw, and the writes commit
 * only if none of those documents changed since.
 */
export class Transaction extends WriteBatch {
  private readonly reads = new Map<string, number>();
  /**
   * @internal The error that runs the transaction again when its function
   * fails with it: a conflict from check(), or a read that the
   * projection had not caught up for in time.
   */
  retry?: FlyerbaseError;

  /** @internal floors: per path, a version an earlier attempt's conflict reported. */
  constructor(
    db: Flyerbase,
    private readonly floors: ReadonlyMap<string, number> = new Map(),
  ) {
    super(db);
  }

  /**
   * Reads a document, strongly unless consistency is "eventual": what a
   * projection that is behind shows would lose at the commit. The options are
   * as for DocumentReference.get.
   */
  async get<T>(ref: DocumentTarget<T>, opts: Pick<GetOptions, "minVersion" | "consistency"> = {}): Promise<DocumentSnapshot<T>> {
    if (this.writes.length > 0) throw new Error("read every document before the first write");
    const floor = this.floors.get(ref.path);
    const minVersion = floor === undefined ? opts.minVersion : Math.max(floor, opts.minVersion ?? 0);
    let snap: DocumentSnapshot<T>;
    try {
      snap = await (ref as DocumentReference<T>).get({ minVersion, consistency: opts.consistency ?? "strong", source: "server" });
    } catch (e) {
      if (e instanceof FlyerbaseError && e.status === 503) this.retry = e;
      throw e;
    }
    this.reads.set(ref.path, snap.version);
    return snap;
  }

  /**
   * check asks the server whether every document read is still at the
   * version read, checked against the log rather than the projection, and
   * fails with a conflict FlyerbaseError if one has moved. In
   * runTransaction, that conflict runs the function again. Use it before
   * acting on a decision made from reads alone: they may lag the latest
   * writes, and each is of its own moment, so two of them can show half of
   * somebody else's commit. When check passes, all were true at the same
   * moment. commit() of a transaction with no writes sends nothing. Call it
   * before any write.
   */
  async check(): Promise<void> {
    if (this.writes.length > 0) throw new Error("check is for a transaction with no writes; commit checks the reads of one that writes");
    if (this.reads.size === 0) return;
    const reads = [...this.reads].map(([path, version]) => ({ path, version }));
    try {
      await this.db.request("POST", "/v1/transactions/commit", { reads, writes: [] });
    } catch (e) {
      if (e instanceof FlyerbaseError && e.conflict) this.retry = e;
      throw e;
    }
  }

  /** @internal A transaction with no writes commits nothing. Its reads are not checked: that is what check() is for. */
  override commit(): Promise<CommitResult> {
    if (this.writes.length === 0) return Promise.resolve({ transactionId: "", writes: [] });
    const reads = [...this.reads].map(([path, version]) => ({ path, version }));
    return this.send("/v1/transactions/commit", { reads }, [], this.reads);
  }
}

/** A listener, as latency compensation sees it. */
interface Watcher {
  /** Whether a write to path can change what it shows. */
  shows(path: string): boolean;
  /** Such a write, or several at once, started, were confirmed or failed. */
  local(): void;
  /** The server version the listener has for path; undefined if it has none. */
  serverVersion(path: string): number | undefined;
  /** Whether what others write to path comes to it. */
  holds(path: string): boolean;
}

/** Sorts docs as q does; undefined if only the server knows how. */
function inOrder(q: QueryJSON, docs: DocumentSnapshot[]): DocumentSnapshot[] | undefined {
  let decided = true;
  docs.sort((a, b) => {
    const c = compare(q, a.path, a.raw()!, b.path, b.raw()!, a.types, b.types);
    if (c === undefined) decided = false;
    return c ?? 0;
  });
  return decided ? docs : undefined;
}

/** The changes from a to b, matched by path; a new version of the same data is one only if metadata is asked for. */
function diff(a: DocumentSnapshot[], b: DocumentSnapshot[], metadata: boolean): DocumentChange[] {
  const before = new Map(a.map((d) => [d.path, d]));
  const after = new Set(b.map((d) => d.path));
  const out: Omit<DocumentChange, "oldIndex" | "newIndex">[] = [];
  for (const d of a) if (!after.has(d.path)) out.push({ type: "removed", doc: d });
  for (const d of b) {
    const prev = before.get(d.path);
    if (!prev) out.push({ type: "added", doc: d });
    else if (snapshotKey(prev, metadata) !== snapshotKey(d, metadata)) out.push({ type: "modified", doc: d });
  }
  return placed(out, a, b);
}

function parentOf(path: string): string {
  return path.slice(0, path.lastIndexOf("/"));
}

/** What a listener compares to skip a repeat: the data, plus metadata if asked. */
function snapshotKey(s: DocumentSnapshot, metadata: boolean): string {
  const d = [s.raw() ?? null, s.types ?? null];
  return canonicalJSON(metadata ? [s.version, s.hasPendingWrites, s.fromCache, ...d] : d);
}

/**
 * JSON with object keys sorted, so the same data compares equal whether it
 * came from a local write (keys in the order written) or the server (keys
 * sorted).
 */
function canonicalJSON(v: unknown): string {
  return JSON.stringify(v, (_k, x: unknown) =>
    x !== null && typeof x === "object" && !Array.isArray(x)
      ? Object.fromEntries(Object.entries(x as Record<string, unknown>).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
      : x,
  );
}

/** @internal What a reference or query is: in which stores, and what in them. */
export interface Identity {
  stores: readonly object[];
  key: string;
}

/** @internal A text that is the same for the same value, whether it has our value classes or Firebase's. */
export const valueKey = (v: unknown): string => {
  const types: TypeMap = {};
  return canonicalJSON([encodeValue(v, isRef, "v", types), types]);
};

/** @internal The same for the document or page that a query begins or ends at. */
export const cursorKey = (c: string | CursorDocument): unknown => (typeof c === "string" ? c : [c.path, encoded(plainSnapshot(c).data() as Data | undefined)]);

const converterOf = (o: object): unknown => (o as { converter?: unknown }).converter ?? null;

function sameIdentity(a: object, b: object): boolean {
  if (a === b) return true;
  const x = (a as { identity?: () => Identity }).identity?.();
  const y = (b as { identity?: () => Identity }).identity?.();
  if (!x || !y || converterOf(a) !== converterOf(b)) return false;
  return x.key === y.key && x.stores.length === y.stores.length && x.stores.every((s, i) => s === y.stores[i]);
}

/**
 * Whether two references mean the same document or collection, in the same
 * client and with the same converter. Like queryEqual() and snapshotEqual(),
 * it also compares what @flyerbase/web-firestore hands out.
 */
export function refEqual(a: { readonly path: string; readonly parent: unknown }, b: { readonly path: string; readonly parent: unknown }): boolean {
  return sameIdentity(a, b);
}

/**
 * Whether two queries ask the same: the same collection, filters and orders in
 * the same order, limit and cursor, in the same client and with the same converter.
 */
export function queryEqual(a: QueryLike, b: QueryLike): boolean {
  return sameIdentity(a, b);
}

/** A query or collection of any store. */
export interface QueryLike {
  orderBy(field: string, direction?: "asc" | "desc"): unknown;
}

/** A snapshot of a document of any store. */
export interface DocumentSnapshotLike {
  readonly path: string;
  readonly version: number;
  readonly exists: boolean;
  readonly hasPendingWrites: boolean;
  readonly ref: { readonly path: string; readonly parent: unknown };
  data(): unknown;
}

/** A snapshot of a query of any store. */
export interface QuerySnapshotLike {
  readonly docs: readonly DocumentSnapshotLike[];
  readonly fromCache: boolean;
}

/**
 * Whether two snapshots show the same: for documents, the same document at the
 * same version with the same data; for queries, the same documents in the same
 * order, and both or neither from the cache. What changed since the snapshot
 * before isn't compared.
 */
export function snapshotEqual(a: DocumentSnapshotLike, b: DocumentSnapshotLike): boolean;
export function snapshotEqual(a: QuerySnapshotLike, b: QuerySnapshotLike): boolean;
export function snapshotEqual(a: DocumentSnapshotLike | QuerySnapshotLike, b: DocumentSnapshotLike | QuerySnapshotLike): boolean {
  if (a === b) return true;
  if ("docs" in a || "docs" in b) {
    if (!("docs" in a && "docs" in b)) return false;
    return a.fromCache === b.fromCache && a.docs.length === b.docs.length && a.docs.every((d, i) => snapshotEqual(d, b.docs[i]));
  }
  if (a.version !== b.version || a.exists !== b.exists || a.hasPendingWrites !== b.hasPendingWrites || !refEqual(a.ref, b.ref)) return false;
  const data = (s: DocumentSnapshotLike) => canonicalJSON(encoded(plainSnapshot(s).data() as Data | undefined));
  return data(a) === data(b);
}

/** data and its type map after the local write w; undefined data: the document does not exist. */
function applyLocal(data: Data | undefined, types: TypeMap | undefined, w: PendingWrite): [Data | undefined, TypeMap | undefined] {
  switch (w.op) {
    case "create":
    case "set":
      [data, types] = [structuredClone(w.data), nextTypes(w.op, types, w.types, [])];
      break;
    case "update":
    case "merge":
      if (data === undefined && w.op === "update") return [undefined, undefined];
      [data, types] = [applyUpdate(data ?? {}, w.data ?? {}), nextTypes("update", types, w.types, Object.keys(w.data ?? {}))];
      break;
    case "delete":
      return [undefined, undefined];
  }
  for (const t of w.transforms ?? []) {
    const r = transformed(t, valueAt(data, parseFieldPath(t.field)), types);
    // What a count comes to is settled where it is first shown, as in Firestore: the server's
    // own change can come before its answer to the write, and mustn't be counted on again.
    if (t.op === "increment") t.result = r.value;
    data = applyUpdate(data ?? {}, { [t.field]: r.value });
    types = nextTypes("update", types, r.types, [t.field]);
  }
  return [data, types];
}

function valueAt(v: unknown, segs: string[]): unknown {
  for (const s of segs) v = v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Data)[s] : undefined;
  return v;
}

/** JSON leaves undefined out, or makes it null, which finds other documents than the caller meant. */
function refuseUndefined(f: FilterShape): void {
  if ("or" in f) return f.or.forEach(refuseUndefined);
  if ("and" in f) return f.and.forEach(refuseUndefined);
  if (f.value === undefined || (Array.isArray(f.value) && f.value.includes(undefined))) {
    throw new FlyerbaseError(400, `where(): the value for ${f.field} is undefined`);
  }
}

/** A filter with its values in the Data API's form. */
function encodeFilter(f: FilterShape): FilterShape {
  if ("or" in f) return { or: f.or.map(encodeFilter) };
  if ("and" in f) return { and: f.and.map(encodeFilter) };
  return { ...f, ...encodeFilterValue(f.value, isRef) };
}

interface ListenHandlers {
  snapshot(docs: DocumentSnapshot[], readAt: number): void;
  change(c: WireChange, seq: number, newIndex: number, more: boolean): void;
  /** The listener is idle and caught up with the log up to seq. */
  sync?(seq: number): void;
  /** The server can't be reached. */
  offline(): Promise<void>;
  error?: (e: Error) => void;
}

/**
 * Opens a listener over SSE and keeps it open: on a dropped connection or
 * an expired stream it reconnects with the last event id, and the gateway
 * continues without a new snapshot if nothing changed in between.
 */
function listen(db: Flyerbase, params: string, h: ListenHandlers): Unsubscribe {
  const ctl = new AbortController();
  let lastId = "";
  let backoff = 250;
  const run = async () => {
    while (!ctl.signal.aborted) {
      let wait = 0;
      try {
        const headers = await db.headers({ Accept: "text/event-stream" });
        if (lastId) headers["Last-Event-ID"] = lastId;
        const res = await db.fetcher(`${db.realtimeUrl}/v1/listen?${params}`, { headers, signal: ctl.signal });
        if (!res.ok || !res.body) {
          const body = await res.text().catch(() => "");
          let msg = res.statusText;
          try {
            msg = JSON.parse(body).error ?? msg;
          } catch {
            // not JSON
          }
          throw new FlyerbaseError(res.status, msg, undefined, retryAfter(res));
        }
        backoff = 250;
        for await (const ev of readEvents(res.body)) {
          const data = JSON.parse(ev.data);
          switch (ev.event) {
            case "snapshot":
              lastId = ev.id;
              h.snapshot((data.documents as DocJSON[]).map((d) => toSnapshot(d, db)), data.readAt);
              break;
            case "change":
              lastId = ev.id;
              h.change(
                {
                  type: data.type,
                  doc: new DocumentSnapshot(data.path, data.type === "removed" ? undefined : data.data, data.version, false, false, data.type === "removed" ? undefined : data.types, db),
                },
                eventPosition(ev.id),
                data.newIndex ?? -1,
                data.more === true,
              );
              break;
            case "sync":
              lastId = ev.id;
              if (eventPosition(ev.id) > 0) h.sync?.(eventPosition(ev.id));
              break;
            case "expired":
              lastId = ev.id;
              break;
            case "reset":
              lastId = ""; // start over with a snapshot
              break;
          }
        }
      } catch (e) {
        if (ctl.signal.aborted) return;
        if (e instanceof FlyerbaseError && e.throttled) {
          wait = (e.retryAfter ?? 0) * 1000;
        } else if (e instanceof FlyerbaseError && e.status >= 400 && e.status < 500) {
          h.error?.(e);
          return; // retrying will not help
        }
        // Until the server can be reached, what the cache has is better than nothing.
        if (db.cache && unreachable(e)) void h.offline();
      }
      if (ctl.signal.aborted) return;
      await sleep(Math.max(backoff, wait));
      backoff = Math.min(backoff * 2, 10_000);
    }
  };
  void run();
  return () => ctl.abort();
}

/**
 * fields applied to data as the Data API applies an update: each key is a
 * dotted field path, and an undefined value removes the field.
 */
export function applyUpdate(data: Data, fields: Data): Data {
  const out = structuredClone(data);
  for (const [path, value] of Object.entries(fields)) {
    let segs: string[];
    try {
      segs = parseFieldPath(path);
    } catch {
      segs = path.split("."); // the server will refuse it
    }
    let cur: Data = out;
    for (const seg of segs.slice(0, -1)) {
      const nextVal = cur[seg];
      if (nextVal === null || typeof nextVal !== "object" || Array.isArray(nextVal)) cur[seg] = {};
      cur = cur[seg] as Data;
    }
    const last = segs[segs.length - 1];
    if (value === undefined) delete cur[last];
    else cur[last] = structuredClone(value);
  }
  return out;
}

function ifMatch(opts: WriteOptions): Record<string, string> | undefined {
  return opts.ifVersion === undefined ? undefined : { "If-Match": `"${opts.ifVersion}"` };
}

function trimPath(p: string): string {
  return p.replace(/^\/+|\/+$/g, "");
}

function encodePath(p: string): string {
  return p.split("/").map(encodeURIComponent).join("/");
}

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

const ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";

/** A random 20-character document id, as Firestore makes. */
export function newId(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(20));
  let s = "";
  for (const b of bytes) s += ALPHABET[b % ALPHABET.length];
  return s;
}
