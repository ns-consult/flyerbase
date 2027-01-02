// firestoreAdapter: the DataStore surface over firebase/firestore, so the
// app's call sites already speak the Flyerbase shape before a slice moves.
import {
  Bytes as FsBytes,
  DocumentReference as FsDocRef,
  FieldPath as FsFieldPath,
  and as fsAnd,
  average as fsAverage,
  count as fsCount,
  getAggregateFromServer,
  sum as fsSum,
  type AggregateSpec,
  documentId as fsDocumentId,
  or as fsOr,
  FirestoreError,
  GeoPoint as FsGeoPoint,
  Timestamp as FsTimestamp,
  VectorValue,
  arrayRemove,
  arrayUnion,
  collection as fsCollection,
  collectionGroup as fsCollectionGroup,
  deleteDoc,
  deleteField,
  increment,
  doc as fsDoc,
  getDoc,
  getDocs,
  endAt as fsEndAt,
  endBefore as fsEndBefore,
  limit as fsLimit,
  limitToLast as fsLimitToLast,
  onSnapshot as fsOnSnapshot,
  orderBy as fsOrderBy,
  query as fsQuery,
  runTransaction as fsRunTransaction,
  serverTimestamp,
  setDoc,
  startAfter as fsStartAfter,
  startAt as fsStartAt,
  updateDoc,
  vector,
  waitForPendingWrites,
  where as fsWhere,
  writeBatch,
  type DocumentData,
  type DocumentSnapshot as FsDocSnap,
  type Firestore,
  type Query as FsQuery,
  type QueryConstraint,
  type QueryNonFilterConstraint,
  type QueryFilterConstraint,
  type QuerySnapshot as FsQuerySnap,
  type Transaction as FsTx,
} from "firebase/firestore";
import { Bytes, cursorKey, FieldValue, FlyerbaseError, GeoPoint, Timestamp, named, plainData, typedDocument, typedQuery, newId, parseFieldPath, transactionLimits, valueKey, type Identity } from "@flyerbase/web";
import type { AggregateField, AggregateSnapshot, Converter, CursorDocument, FilterShape } from "@flyerbase/web";
import { above, withRef } from "./refs.js";
import type {
  Batch,
  CollRef,
  Data,
  DataStore,
  DocChange,
  DocRef,
  DocSnap,
  ListenOptions,
  QueryRef,
  QuerySnap, SetOptions,
  Tx,
  Unsubscribe,
  WhereOp,
  WriteAck,
  WriteOptions,
} from "./store.js";

export interface FirestoreAdapterOptions {
  /**
   * Maps a document read from Firestore to Flyerbase data. Default:
   * fromFirestore, the mapping the Firebase bridge uses, with references of
   * this store.
   */
  fromFirestore?: (path: string, data: DocumentData) => Data;
  /** Maps data before it is written to Firestore. Default: toFirestore. Values in filters are always mapped by that. */
  toFirestore?: (path: string, data: Data) => DocumentData;
  /**
   * Record a manifest of each batch or transaction that changes two or
   * more documents, at _mirror_txn/{id} in the same commit, so the
   * Firebase bridge mirrors them as one Flyerbase transaction. Turn it on
   * for slices whose reads move before their writes (stage 5). The
   * project's Security Rules must let clients create those documents.
   *
   * A commit that changes more than maxGroupMembers documents is refused
   * with status 400 before anything is written: Firestore would take it, and
   * the bridge could not mirror it whole. With include, only the documents
   * it returns true for count: those of the slices that are mirrored, as in
   * the bridge's own include.
   * Default false.
   */
  recordGroups?: boolean | { include?: (path: string) => boolean };
}

/** Where manifests go; the bridge's groupCollection. */
export const groupCollection = "_mirror_txn";
const groupTTLms = 7 * 24 * 3600 * 1000;

/**
 * The most mirrored documents one commit may change with recordGroups: 249.
 * The bridge reads and writes each one with an entry in its ledger, and a
 * record of where the changes came from, in one Flyerbase transaction.
 */
export const maxGroupMembers = Math.floor((Math.min(transactionLimits.reads, transactionLimits.writes) - 2) / 2);

/**
 * The manifest of a commit, in the format the bridge's groupManifest
 * writes: every path changed, the ones deleted, a server timestamp near
 * the commit time and an expiry for a TTL policy. Undefined for fewer than
 * two documents.
 */
function manifest(ops: { path: string; deleted: boolean }[], include?: (path: string) => boolean): DocumentData | undefined {
  const last = new Map<string, boolean>();
  for (const o of ops) last.set(o.path, o.deleted);
  if (last.size < 2) return undefined;
  const members = [...last.keys()].filter((p) => include?.(p) ?? true).length;
  if (members > maxGroupMembers) {
    throw new FlyerbaseError(400, `this commit changes ${members} mirrored documents, and at most ${maxGroupMembers} can be mirrored as one: commit fewer at once`);
  }
  return {
    paths: [...last.keys()],
    deletes: [...last].filter(([, d]) => d).map(([p]) => p),
    at: serverTimestamp(),
    expireAt: FsTimestamp.fromMillis(Date.now() + groupTTLms),
  };
}

/**
 * fromFirestore maps Firestore values to the web SDK's, as the Firebase bridge
 * does, so that a field is the same from either store: Timestamp, GeoPoint and
 * Bytes to the classes of @flyerbase/web, a vector to the map that Firestore
 * stores, NaN and Infinity to null. ref makes a reference; without it
 * Firebase's own stays, which both stores take in a write.
 */
export function fromFirestore(v: unknown, ref: (r: FsDocRef) => unknown = (r) => r): unknown {
  if (v === null || v === undefined) return null;
  if (typeof v === "number") return Number.isFinite(v) ? v : null;
  if (typeof v !== "object") return v;
  if (v instanceof FsTimestamp) return new Timestamp(v.seconds, v.nanoseconds);
  if (v instanceof FsGeoPoint) return new GeoPoint(v.latitude, v.longitude);
  if (v instanceof FsDocRef) return ref(v);
  if (v instanceof FsBytes) return Bytes.fromUint8Array(v.toUint8Array());
  if (v instanceof VectorValue) return { __type__: "__vector__", value: v.toArray() };
  if (v instanceof Date) return Timestamp.fromDate(v);
  if (Array.isArray(v)) return v.map((x) => fromFirestore(x, ref));
  const out: Data = {};
  for (const [k, x] of Object.entries(v)) out[k] = fromFirestore(x, ref);
  return out;
}

/** A reference of any store: known by its methods, which no data has. */
export function isDocRef(v: unknown): v is DocRef {
  const o = v as DocRef | null;
  return o !== null && typeof o === "object" && typeof o.path === "string" && typeof o.set === "function" && typeof o.onSnapshot === "function";
}

/**
 * toFirestore is the way back: the web SDK's values, references of any store,
 * and increment() and the like, as Firestore's. Firebase's own values, serverTimestamp() and the like
 * stay as they are.
 */
export function toFirestore(v: unknown, firestore: Firestore): unknown {
  if (v === null || typeof v !== "object") return v;
  if (v instanceof FieldValue) {
    if (v.op === "serverTimestamp") return serverTimestamp();
    if (v.op === "deleteField") return deleteField();
    if (v.op === "increment") return increment(v.operand as number);
    const list = toFirestore(v.operand, firestore) as unknown[];
    return v.op === "arrayUnion" ? arrayUnion(...list) : arrayRemove(...list);
  }
  if (v instanceof Timestamp) return new FsTimestamp(v.seconds, v.nanoseconds);
  if (v instanceof GeoPoint) return new FsGeoPoint(v.latitude, v.longitude);
  if (v instanceof Bytes) return FsBytes.fromUint8Array(v.toUint8Array());
  if (v instanceof Uint8Array) return FsBytes.fromUint8Array(v);
  if (isDocRef(v)) return fsDoc(firestore, v.path);
  if (Array.isArray(v)) return v.map((x) => toFirestore(x, firestore));
  const proto: unknown = Object.getPrototypeOf(v);
  if (proto !== Object.prototype && proto !== null) return v;
  const o = v as Data;
  if (o.__type__ === "__vector__" && Array.isArray(o.value)) return vector(o.value as number[]);
  return Object.fromEntries(Object.entries(o).map(([k, x]) => [k, toFirestore(x, firestore)]));
}

/** Data that the caller may change: its maps and lists are new, its values can't be changed. */
function copy(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(copy);
  if (v === null || typeof v !== "object" || Object.getPrototypeOf(v) !== Object.prototype) return v;
  return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, copy(x)]));
}

/** The Flyerbase status for a Firestore error code, so callers check e.conflict either way. */
const statusOf: Record<string, number> = {
  "already-exists": 409,
  aborted: 409,
  "not-found": 404,
  "permission-denied": 403,
  unauthenticated: 401,
  "invalid-argument": 400,
  "failed-precondition": 400,
  "resource-exhausted": 429,
  unavailable: 503,
  "deadline-exceeded": 504,
};

/** toFlyerbaseError turns a FirestoreError into a FlyerbaseError with the matching status. */
export function toFlyerbaseError(e: unknown): unknown {
  // Checked by shape: the SDK's errors are not always instances of the
  // exported FirestoreError class.
  if (e instanceof FirestoreError || (e instanceof Error && e.name === "FirebaseError" && typeof (e as { code?: unknown }).code === "string")) {
    const code = (e as FirestoreError).code;
    return new FlyerbaseError(statusOf[code] ?? 500, `firestore ${code}: ${e.message}`);
  }
  return e;
}

async function wrap<T>(p: () => Promise<T>): Promise<T> {
  try {
    return await p();
  } catch (e) {
    throw toFlyerbaseError(e);
  }
}

const unsupportedVersion = () =>
  new Error("ifVersion other than 0 is not supported over Firestore (the web SDK has no update time); use runTransaction");

class Snap implements DocSnap {
  constructor(
    readonly ref: DocRef,
    private readonly fields: Data | undefined,
    readonly fromCache = false,
    readonly hasPendingWrites = false,
    /** Firestore's own snapshot, which a query may begin or end at. */
    readonly native?: FsDocSnap,
  ) {}
  get path(): string {
    return this.ref.path;
  }
  get id(): string {
    return this.ref.id;
  }
  get exists(): boolean {
    return this.fields !== undefined;
  }
  get version(): number {
    return this.exists ? 1 : 0;
  }
  data(): Data | undefined {
    return this.fields === undefined ? undefined : (copy(this.fields) as Data);
  }
  get(field: string): unknown {
    let cur: unknown = this.fields;
    let segs: string[];
    try {
      segs = parseFieldPath(field);
    } catch {
      segs = field.split(".");
    }
    for (const seg of segs) {
      if (cur === null || typeof cur !== "object") return undefined;
      cur = (cur as Data)[seg];
    }
    return cur;
  }
}

class QSnap implements QuerySnap {
  constructor(
    readonly docs: DocSnap[],
    readonly changes: DocChange[],
    readonly nextCursor: string | undefined,
    readonly fromCache: boolean,
  ) {}
  get size(): number {
    return this.docs.length;
  }
  get empty(): boolean {
    return this.docs.length === 0;
  }
  forEach(fn: (doc: DocSnap) => void): void {
    for (const d of this.docs) fn(d);
  }
}

/** The data of a merge for Firestore: an undefined value removes the field, in maps too. */
function removals(data: DocumentData): DocumentData {
  const plain = (v: unknown): v is DocumentData => v !== null && typeof v === "object" && Object.getPrototypeOf(v) === Object.prototype;
  return Object.fromEntries(Object.entries(data).map(([k, v]) => [k, v === undefined ? deleteField() : plain(v) ? removals(v) : v]));
}

type Merging = { merge: true } | { mergeFields: FsFieldPath[] };

/** How Firestore's set() merges, if it does. */
function merging(data: Data, opts: SetOptions): Merging | undefined {
  // The same names are refused as on the other side.
  if (opts.mergeFields) return named(data, opts.mergeFields) && { mergeFields: opts.mergeFields.map((f) => new FsFieldPath(...parseFieldPath(f))) };
  return opts.merge ? { merge: true } : undefined;
}

/**
 * The Firestore update for Flyerbase fields: an undefined value removes the
 * field, and a name in backticks is one segment of its path, dots and all.
 */
function updateFields(fields: Data): [FsFieldPath, unknown, ...unknown[]] | [DocumentData] {
  const all = Object.entries(fields).map(([k, v]): [FsFieldPath, unknown] => [
    k.includes("`") ? new FsFieldPath(...parseFieldPath(k)) : new FsFieldPath(...k.split(".")),
    v === undefined ? deleteField() : v,
  ]);
  const [first, ...more] = all;
  return first ? [...first, ...more.flat()] : [{}];
}

class Adapter implements DataStore {
  constructor(
    readonly firestore: Firestore,
    private readonly given: Pick<FirestoreAdapterOptions, "fromFirestore" | "toFirestore">,
    readonly recordGroups: boolean | { include?: (path: string) => boolean },
  ) {}

  from(path: string, data: DocumentData): Data {
    return this.given.fromFirestore?.(path, data) ?? (fromFirestore(data, (r) => new FsDoc(this, r)) as Data);
  }
  to(path: string, data: Data): DocumentData {
    return this.given.toFirestore?.(path, data) ?? (toFirestore(data, this.firestore) as DocumentData);
  }

  /** Adds the commit's manifest to w, when groups are recorded and it changes two or more documents. */
  record(w: Writer, ops: { path: string; deleted: boolean }[]): void {
    if (!this.recordGroups) return;
    const m = manifest(ops, this.recordGroups === true ? undefined : this.recordGroups.include);
    if (m) w.set(fsDoc(fsCollection(this.firestore, groupCollection)), m);
  }

  snap(s: FsDocSnap): DocSnap {
    // A server time is the device's until the server has answered, as the web SDK has it.
    const d = s.data({ serverTimestamps: "estimate" });
    return new Snap(new FsDoc(this, s.ref), d === undefined ? undefined : this.from(s.ref.path, d), s.metadata.fromCache, s.metadata.hasPendingWrites, s);
  }

  doc(path: string): DocRef {
    return new FsDoc(this, fsDoc(this.firestore, trim(path)));
  }
  collection(path: string): CollRef {
    return new FsColl(this, trim(path), []);
  }
  collectionGroup(id: string): QueryRef {
    return new FsQueryRef(this, id, [], true);
  }
  waitForPendingWrites(): Promise<void> {
    return wrap(() => waitForPendingWrites(this.firestore));
  }
  batch(): Batch {
    return new FsBatch(this);
  }
  runTransaction<T>(fn: (tx: Tx) => Promise<T>): Promise<T> {
    return wrap(() =>
      fsRunTransaction(this.firestore, async (t) => {
        const tx = new FsTxn(this, t);
        const out = await fn(tx);
        this.record(t, tx.written);
        return out;
      }),
    );
  }
}

/** firestoreAdapter gives the Flyerbase data surface over a Firestore instance. */
export function firestoreAdapter(firestore: Firestore, opts: FirestoreAdapterOptions = {}): DataStore {
  return new Adapter(firestore, opts, opts.recordGroups ?? false);
}

function trim(p: string): string {
  return p.replace(/^\/+|\/+$/g, "");
}

function refOf(a: Adapter, r: DocRef<unknown>): FsDocRef {
  if (r instanceof FsDoc && r.a === a) return r.ref;
  throw new Error(`${r.path}: a reference from another store; use this store's doc()`);
}

class FsDoc implements DocRef {
  constructor(
    readonly a: Adapter,
    readonly ref: FsDocRef,
  ) {}
  get path(): string {
    return this.ref.path;
  }
  get id(): string {
    return this.ref.id;
  }
  withConverter<U>(converter: Converter<U>): DocRef<U>;
  withConverter(converter: null): DocRef;
  withConverter<U>(converter: Converter<U> | null): DocRef<U> {
    return typedDocument<DocRef>(this, converter) as unknown as DocRef<U>;
  }
  /** @internal What refEqual() and queryEqual() compare. */
  identity(): Identity {
    return { stores: [this.a.firestore], key: `doc ${this.path}` };
  }
  get parent(): CollRef {
    return this.a.collection(this.ref.parent.path);
  }
  collection(path: string): CollRef {
    return this.a.collection(`${this.path}/${trim(path)}`);
  }
  get(): Promise<DocSnap> {
    return wrap(async () => this.a.snap(await getDoc(this.ref)));
  }
  create(data: Data): Promise<WriteAck> {
    return wrap(() =>
      fsRunTransaction(this.a.firestore, async (t) => {
        if ((await t.get(this.ref)).exists()) throw new FlyerbaseError(409, `${this.path} already exists`);
        t.set(this.ref, this.a.to(this.path, data));
        return { path: this.path, version: 1 };
      }),
    );
  }
  set(data: Data, opts: SetOptions = {}): Promise<WriteAck> {
    if (opts.ifVersion === 0) return this.create(data);
    if (opts.ifVersion !== undefined) return Promise.reject(unsupportedVersion());
    return wrap(async () => {
      const how = merging(data, opts);
      if (how) await setDoc(this.ref, removals(this.a.to(this.path, data)), how);
      else await setDoc(this.ref, this.a.to(this.path, data));
      return { path: this.path, version: 1 };
    });
  }
  update(fields: Data, opts: WriteOptions = {}): Promise<WriteAck> {
    if (opts.ifVersion !== undefined) return Promise.reject(unsupportedVersion());
    return wrap(async () => {
      const [field, ...rest] = updateFields(this.a.to(this.path, fields));
      await (field instanceof FsFieldPath ? updateDoc(this.ref, field, rest[0], ...rest.slice(1)) : updateDoc(this.ref, field));
      return { path: this.path, version: 1 };
    });
  }
  delete(opts: WriteOptions = {}): Promise<WriteAck> {
    if (opts.ifVersion !== undefined) return Promise.reject(unsupportedVersion());
    return wrap(async () => {
      await deleteDoc(this.ref);
      return { path: this.path, version: 0 };
    });
  }
  onSnapshot(next: (snap: DocSnap) => void, error?: (e: Error) => void, opts: ListenOptions = {}): Unsubscribe {
    return fsOnSnapshot(
      this.ref,
      { includeMetadataChanges: opts.includeMetadataChanges === true },
      (s) => next(this.a.snap(s)),
      (e) => error?.(toFlyerbaseError(e) as Error),
    );
  }
}

type Step =
  | { kind: "where"; filter: FilterShape }
  | { kind: "orderBy"; field: string; direction: "asc" | "desc" }
  | { kind: "limit" | "limitToLast"; n: number }
  | { kind: "startAfter" | "startAt"; cursor: string | CursorDocument }
  | { kind: "endBefore" | "endAt"; cursor: CursorDocument };

const cursors = { startAt: fsStartAt, startAfter: fsStartAfter, endAt: fsEndAt, endBefore: fsEndBefore };

const filterKey = (f: FilterShape): unknown => ("or" in f ? { or: f.or.map(filterKey) } : "and" in f ? { and: f.and.map(filterKey) } : [f.field, f.op, valueKey(f.value)]);

class FsQueryRef implements QueryRef {
  constructor(
    readonly a: Adapter,
    /** A collection path, or the collection group id when group is set. */
    readonly path: string,
    readonly steps: Step[],
    readonly group = false,
  ) {}
  /** @internal What queryEqual() compares. Filters, orders, and the last limit and cursor count, as in the web SDK. */
  identity(): Identity {
    const of = <K extends Step["kind"]>(...kinds: K[]) => this.steps.filter((s): s is Extract<Step, { kind: K }> => (kinds as string[]).includes(s.kind));
    const cursor = of("startAt", "startAfter", "endAt", "endBefore").at(-1);
    const key = JSON.stringify([
      this.path,
      this.group,
      of("where").map((s) => filterKey(s.filter)),
      of("orderBy").map((s) => [s.field, s.direction]),
      of("limit", "limitToLast").at(-1),
      cursor && [cursor.kind, cursorKey(cursor.cursor)],
    ]);
    return { stores: [this.a.firestore], key };
  }
  protected with(s: Step): QueryRef {
    return new FsQueryRef(this.a, this.path, [...this.steps, s], this.group);
  }
  withConverter<U>(converter: Converter<U>): QueryRef<U>;
  withConverter(converter: null): QueryRef;
  withConverter<U>(converter: Converter<U> | null): QueryRef<U> {
    return typedQuery<QueryRef>(this, converter) as unknown as QueryRef<U>;
  }
  where(field: string, op: WhereOp, value: unknown): QueryRef;
  where(f: FilterShape): QueryRef;
  where(f: string | FilterShape, op?: WhereOp, value?: unknown): QueryRef {
    if (typeof f === "string" && value === undefined) throw new FlyerbaseError(400, `where(): the value for ${f} is undefined`);
    return this.with({ kind: "where", filter: typeof f === "string" ? { field: f, op: op!, value } : f });
  }
  orderBy(field: string, direction: "asc" | "desc" = "asc"): QueryRef {
    return this.with({ kind: "orderBy", field, direction });
  }
  limit(n: number): QueryRef {
    if (!Number.isInteger(n) || n < 1) throw new FlyerbaseError(400, `limit() needs a whole number above 0, not ${n}`);
    return this.with({ kind: "limit", n });
  }
  limitToLast(n: number): QueryRef {
    if (!Number.isInteger(n) || n < 1) throw new FlyerbaseError(400, `limitToLast() needs a whole number above 0, not ${n}`);
    return this.with({ kind: "limitToLast", n });
  }
  /** cursor is a document, or its path, as nextCursor gives it. */
  startAfter(cursor: string | CursorDocument): QueryRef {
    return this.with({ kind: "startAfter", cursor });
  }
  startAt(cursor: string | CursorDocument): QueryRef {
    return this.with({ kind: "startAt", cursor });
  }
  endBefore(cursor: CursorDocument): QueryRef {
    return this.with({ kind: "endBefore", cursor });
  }
  endAt(cursor: CursorDocument): QueryRef {
    return this.with({ kind: "endAt", cursor });
  }

  /** The last limit and the last cursor: each takes the place of the one before, as in the web SDK. */
  private window(): { limit?: Extract<Step, { n: number }>; cursor?: Extract<Step, { cursor: unknown }> } {
    const limit = this.steps.filter((s): s is Extract<Step, { n: number }> => "n" in s).at(-1);
    const cursor = this.steps.filter((s): s is Extract<Step, { cursor: unknown }> => "cursor" in s).at(-1);
    const ends = cursor?.kind === "endAt" || cursor?.kind === "endBefore";
    if (limit?.kind === "limitToLast") {
      if (!this.steps.some((s) => s.kind === "orderBy")) throw new FlyerbaseError(400, "limitToLast() needs an orderBy()");
      // Firestore takes these together; Flyerbase doesn't.
      if (cursor && !ends) throw new FlyerbaseError(400, "limitToLast() goes with endAt() or endBefore(), not with startAt() or startAfter()");
    }
    if (ends && limit?.kind === "limit") throw new FlyerbaseError(400, "endAt() and endBefore() go with limitToLast(), not with limit()");
    return { limit, cursor };
  }

  /**
   * Firestore's aggregation query. count's upTo has no Firestore
   * equivalent and is refused.
   */
  async aggregate<T extends Record<string, AggregateField>>(spec: T): Promise<{ data: AggregateSnapshot<T>["data"] }> {
    const fs: AggregateSpec = {};
    for (const [alias, a] of Object.entries(spec)) {
      if (a.op === "count") {
        if (a.upTo !== undefined) throw new FlyerbaseError(400, "count upTo is not supported on Firestore");
        fs[alias] = fsCount();
      } else {
        fs[alias] = (a.op === "sum" ? fsSum : fsAverage)(fsField(a.field ?? ""));
      }
    }
    try {
      const snap = await getAggregateFromServer(await this.build(), fs);
      return { data: snap.data() as AggregateSnapshot<T>["data"] };
    } catch (e) {
      throw toFlyerbaseError(e);
    }
  }
  async count(): Promise<number> {
    return (await this.aggregate({ n: { op: "count" } })).data.n;
  }

  /** The Firestore query; a cursor reads its document first. */
  private async build(): Promise<FsQuery> {
    const cs: QueryConstraint[] = [];
    const filters: QueryFilterConstraint[] = [];
    let composite = false;
    const { limit, cursor } = this.window();
    for (const s of this.steps) {
      switch (s.kind) {
        case "where":
          composite ||= !("field" in s.filter);
          filters.push(this.fsFilter(s.filter));
          break;
        case "orderBy":
          cs.push(fsOrderBy(fsField(s.field), s.direction));
          break;
      }
    }
    if (cursor) {
      const given = cursor.cursor;
      let at = given instanceof Snap ? given.native : undefined;
      if (!at) {
        const path = typeof given === "string" ? given : given.path;
        at = await getDoc(fsDoc(this.a.firestore, trim(path)));
        if (!at.exists()) throw new FlyerbaseError(400, `cursor ${path}: no such document`);
      }
      cs.push(cursors[cursor.kind](at));
    }
    if (limit) cs.push(limit.kind === "limitToLast" ? fsLimitToLast(limit.n) : fsLimit(limit.n));
    const from = this.group ? fsCollectionGroup(this.a.firestore, this.path) : fsCollection(this.a.firestore, this.path);
    if (composite) return fsQuery(from, fsAnd(...filters), ...(cs as QueryNonFilterConstraint[]));
    return fsQuery(from, ...(filters as QueryConstraint[]), ...cs);
  }

  /**
   * A Flyerbase filter as a Firestore one. __name__ becomes documentId(),
   * with paths in this collection given as ids, as Firestore wants them in
   * a collection query.
   */
  private fsFilter(f: FilterShape): QueryFilterConstraint {
    if ("or" in f) return fsOr(...f.or.map((g) => this.fsFilter(g)));
    if ("and" in f) return fsAnd(...f.and.map((g) => this.fsFilter(g)));
    if (f.field !== "__name__") return fsWhere(fsField(f.field), f.op, toFirestore(f.value, this.a.firestore));
    const id = (v: unknown) => {
      if (typeof v !== "string" || this.group) return v;
      const p = trim(v);
      return p.startsWith(this.path + "/") ? p.slice(this.path.length + 1) : p;
    };
    return fsWhere(fsDocumentId(), f.op, Array.isArray(f.value) ? f.value.map(id) : id(f.value));
  }

  private qsnap(s: FsQuerySnap, first: boolean): QuerySnap {
    const docs = s.docs.map((d) => this.a.snap(d));
    const changes: DocChange[] = s.docChanges().map((c) => ({ type: first ? "added" : c.type, doc: this.a.snap(c.doc), oldIndex: c.oldIndex, newIndex: c.newIndex }));
    const { limit } = this.window();
    const next = limit?.kind === "limit" && docs.length === limit.n && docs.length > 0 ? docs[docs.length - 1].path : undefined;
    return new QSnap(docs, changes, next, s.metadata.fromCache);
  }

  get(): Promise<QuerySnap> {
    return wrap(async () => this.qsnap(await getDocs(await this.build()), true));
  }

  onSnapshot(next: (snap: QuerySnap) => void, error?: (e: Error) => void, opts: ListenOptions = {}): Unsubscribe {
    let stop: Unsubscribe | undefined;
    let stopped = false;
    let first = true;
    const fail = (e: unknown) => error?.(toFlyerbaseError(e) as Error);
    this.build().then((q) => {
      if (stopped) return;
      stop = fsOnSnapshot(
        q,
        { includeMetadataChanges: opts.includeMetadataChanges === true },
        (s) => {
          const snap = this.qsnap(s, first);
          first = false;
          next(snap);
        },
        fail,
      );
    }, fail);
    return () => {
      stopped = true;
      stop?.();
    };
  }
}

class FsColl extends FsQueryRef implements CollRef {
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  override withConverter<U>(converter: Converter<U>): CollRef<U>;
  override withConverter(converter: null): CollRef;
  override withConverter<U>(converter: Converter<U> | null): CollRef<U> {
    return typedQuery<CollRef>(this, converter) as unknown as CollRef<U>;
  }
  async add(data: Data): Promise<DocRef> {
    const ref = this.doc();
    await ref.set(data);
    return ref;
  }
  get parent(): DocRef | null {
    const p = above(this.path);
    return p === "" ? null : this.a.doc(p);
  }
  doc(id?: string): DocRef {
    return new FsDoc(this.a, fsDoc(this.a.firestore, `${this.path}/${id ?? newId()}`));
  }
}

type Op =
  | { kind: "create" | "set"; ref: FsDocRef; data: Data; how?: Merging }
  | { kind: "update"; ref: FsDocRef; data: Data }
  | { kind: "delete"; ref: FsDocRef };

function checkVersion(kind: string, opts: WriteOptions): void {
  if (opts.ifVersion !== undefined && !(kind === "set" && opts.ifVersion === 0)) throw unsupportedVersion();
}

/**
 * A batch. A web SDK batch has no create, so a batch with a create (or a
 * set with ifVersion 0) commits as a transaction that checks first.
 */
class FsBatch implements Batch {
  private readonly ops: Op[] = [];
  constructor(private readonly a: Adapter) {}
  create(ref: DocRef<unknown>, data: unknown): this {
    this.ops.push({ kind: "create", ref: refOf(this.a, ref), data: plainData(ref, data) });
    return this;
  }
  set(ref: DocRef<unknown>, data: unknown, opts: SetOptions = {}): this {
    checkVersion("set", opts);
    const d = plainData(ref, data, opts);
    this.ops.push({ kind: opts.ifVersion === 0 ? "create" : "set", ref: refOf(this.a, ref), data: d, how: merging(d, opts) });
    return this;
  }
  update(ref: DocRef<unknown>, fields: Data, opts: WriteOptions = {}): this {
    checkVersion("update", opts);
    this.ops.push({ kind: "update", ref: refOf(this.a, ref), data: fields });
    return this;
  }
  delete(ref: DocRef<unknown>, opts: WriteOptions = {}): this {
    checkVersion("delete", opts);
    this.ops.push({ kind: "delete", ref: refOf(this.a, ref) });
    return this;
  }
  commit(): Promise<WriteAck[]> {
    const acks = this.ops.map((o) => ({ path: o.ref.path, version: o.kind === "delete" ? 0 : 1 }));
    const written = this.ops.map((o) => ({ path: o.ref.path, deleted: o.kind === "delete" }));
    if (!this.ops.some((o) => o.kind === "create")) {
      return wrap(async () => {
        const b = writeBatch(this.a.firestore);
        for (const o of this.ops) apply(this.a, b, o);
        this.a.record(b, written);
        await b.commit();
        return acks;
      });
    }
    return wrap(() =>
      fsRunTransaction(this.a.firestore, async (t) => {
        for (const o of this.ops) {
          if (o.kind === "create" && (await t.get(o.ref)).exists()) throw new FlyerbaseError(409, `${o.ref.path} already exists`);
        }
        for (const o of this.ops) apply(this.a, t, o);
        this.a.record(t, written);
        return acks;
      }),
    );
  }
}

interface Writer {
  set(ref: FsDocRef, data: DocumentData): unknown;
  set(ref: FsDocRef, data: DocumentData, opts: Merging): unknown;
  update(ref: FsDocRef, data: DocumentData): unknown;
  update(ref: FsDocRef, field: FsFieldPath, value: unknown, ...more: unknown[]): unknown;
  delete(ref: FsDocRef): unknown;
}

function apply(a: Adapter, w: Writer, o: Op): void {
  if (o.kind === "delete") w.delete(o.ref);
  else if (o.kind === "update") {
    const [field, ...rest] = updateFields(a.to(o.ref.path, o.data));
    if (field instanceof FsFieldPath) w.update(o.ref, field, rest[0], ...rest.slice(1));
    else w.update(o.ref, field);
  }
  else if (o.kind === "set" && o.how) w.set(o.ref, removals(a.to(o.ref.path, o.data)), o.how);
  else w.set(o.ref, a.to(o.ref.path, o.data));
}

/** A transaction: Firestore's own, so reads are checked at commit. */
class FsTxn implements Tx {
  private readonly read = new Map<string, boolean>();
  /** What the transaction changed, in order, for its manifest. */
  readonly written: { path: string; deleted: boolean }[] = [];
  constructor(
    private readonly a: Adapter,
    private readonly t: FsTx,
  ) {}
  async get<T>(ref: DocRef<T>): Promise<DocSnap<T>> {
    const s = await this.t.get(refOf(this.a, ref));
    this.read.set(s.ref.path, s.exists());
    return withRef(this.a.snap(s), ref);
  }
  /** A create in a transaction needs the document read first, as Firestore wants reads before writes. */
  private mustNotExist(r: FsDocRef): void {
    const seen = this.read.get(r.path);
    if (seen === undefined) throw new Error(`${r.path}: get() it in the transaction before create`);
    if (seen) throw new FlyerbaseError(409, `${r.path} already exists`);
  }
  create(ref: DocRef<unknown>, data: unknown): this {
    const r = refOf(this.a, ref);
    this.mustNotExist(r);
    apply(this.a, this.t, { kind: "set", ref: r, data: plainData(ref, data) });
    this.written.push({ path: r.path, deleted: false });
    return this;
  }
  set(ref: DocRef<unknown>, data: unknown, opts: SetOptions = {}): this {
    checkVersion("set", opts);
    const r = refOf(this.a, ref);
    if (opts.ifVersion === 0) this.mustNotExist(r);
    const d = plainData(ref, data, opts);
    apply(this.a, this.t, { kind: "set", ref: r, data: d, how: merging(d, opts) });
    this.written.push({ path: r.path, deleted: false });
    return this;
  }
  update(ref: DocRef<unknown>, fields: Data, opts: WriteOptions = {}): this {
    checkVersion("update", opts);
    const r = refOf(this.a, ref);
    apply(this.a, this.t, { kind: "update", ref: r, data: fields });
    this.written.push({ path: r.path, deleted: false });
    return this;
  }
  delete(ref: DocRef<unknown>, opts: WriteOptions = {}): this {
    checkVersion("delete", opts);
    const r = refOf(this.a, ref);
    apply(this.a, this.t, { kind: "delete", ref: r });
    this.written.push({ path: r.path, deleted: true });
    return this;
  }
}

/** A Flyerbase field path (backticks quote segments) as a Firestore FieldPath. */
function fsField(field: string): FsFieldPath {
  if (field === "__name__") return fsDocumentId();
  return new FsFieldPath(...parseFieldPath(field));
}
