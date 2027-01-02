// seam: the one place an app decides, per slice, whether reads and writes
// go to Firestore or Flyerbase (docs/migrating-from-firebase.md, stage 1).
import { newId, plainData, typedDocument, typedQuery, type Identity } from "@flyerbase/web";
import type { AggregateField, AggregateSnapshot, Converter, CursorDocument, FilterShape } from "@flyerbase/web";
import { above, withRef, withRefs } from "./refs.js";
import type { Batch, CollRef, Data, DataStore, DocRef, DocSnap, ListenOptions, QueryRef, QuerySnap, SetOptions, Tx, Unsubscribe, WhereOp, WriteAck, WriteOptions } from "./store.js";

export interface SeamOptions {
  flyerbase: DataStore;
  firestore: DataStore;
  /**
   * Reads a boolean flag, e.g. (key) => getBoolean(remoteConfig, key). It
   * is read on each store() call, so a flag change applies to the next one.
   */
  flag: (key: string) => boolean;
}

/** One of the two systems. */
export type Side = "flyerbase" | "firestore";

/** Where a slice reads and writes. */
export interface Route {
  read: Side;
  write: Side;
}

export interface Seam {
  /**
   * The store for one slice: reads from Flyerbase when fb.{slice}.read is
   * on, writes to Flyerbase when fb.{slice}.write is on, Firestore
   * otherwise. Batches and transactions go where writes go.
   */
  store(slice: string): DataStore;
  /** Where a slice reads and writes now. */
  route(slice: string): Route;
}

/** @internal Reads a slice's flags. */
export function route(opts: SeamOptions, slice: string): Route {
  return {
    read: opts.flag(`fb.${slice}.read`) ? "flyerbase" : "firestore",
    write: opts.flag(`fb.${slice}.write`) ? "flyerbase" : "firestore",
  };
}

export function seam(opts: SeamOptions): Seam {
  return {
    route: (slice) => route(opts, slice),
    store(slice) {
      const r = route(opts, slice);
      const read = opts[r.read];
      const write = opts[r.write];
      return read === write ? read : new Split(read, write);
    },
  };
}

/** Reads from one store, writes to the other. */
class Split implements DataStore {
  constructor(
    readonly r: DataStore,
    readonly w: DataStore,
  ) {}
  doc(path: string): DocRef {
    return new SplitDoc(this, this.r.doc(path), this.w.doc(path));
  }
  collection(path: string): CollRef {
    return new SplitColl(this, trim(path), this.r.collection(path));
  }
  collectionGroup(id: string): QueryRef {
    return new SplitQuery(this, this.r.collectionGroup(id));
  }
  batch(): Batch {
    return new SplitBatch(this.w.batch());
  }
  runTransaction<T>(fn: (tx: Tx) => Promise<T>): Promise<T> {
    return this.w.runTransaction((tx) => fn(new SplitTx(tx)));
  }
}

const trim = (p: string) => p.replace(/^\/+|\/+$/g, "");

const writeRef = (r: DocRef<unknown>): DocRef<unknown> => (r instanceof SplitDoc ? r.w : r);

class SplitDoc implements DocRef {
  constructor(
    private readonly s: Split,
    readonly r: DocRef,
    readonly w: DocRef,
  ) {}
  get path(): string {
    return this.r.path;
  }
  get id(): string {
    return this.r.id;
  }
  withConverter<U>(converter: Converter<U>): DocRef<U>;
  withConverter(converter: null): DocRef;
  withConverter<U>(converter: Converter<U> | null): DocRef<U> {
    return typedDocument<DocRef>(this, converter) as unknown as DocRef<U>;
  }
  /** @internal What refEqual() and queryEqual() compare. */
  identity(): Identity {
    return { stores: [this.s.r, this.s.w], key: `doc ${this.path}` };
  }
  get parent(): CollRef {
    return this.s.collection(above(this.path));
  }
  collection(path: string): CollRef {
    return this.s.collection(`${this.path}/${path}`);
  }
  async get(): Promise<DocSnap> {
    return withRef(await this.r.get(), this);
  }
  create(data: Data): Promise<WriteAck> {
    return this.w.create(data);
  }
  set(data: Data, opts?: SetOptions): Promise<WriteAck> {
    return this.w.set(data, opts);
  }
  update(fields: Data, opts?: WriteOptions): Promise<WriteAck> {
    return this.w.update(fields, opts);
  }
  delete(opts?: WriteOptions): Promise<WriteAck> {
    return this.w.delete(opts);
  }
  onSnapshot(next: (snap: DocSnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe {
    return this.r.onSnapshot((s) => next(withRef(s, this)), error, opts);
  }
}

class SplitQuery implements QueryRef {
  constructor(
    protected readonly s: Split,
    readonly q: QueryRef,
  ) {}
  /** @internal What queryEqual() compares. */
  identity(): Identity {
    return { stores: [this.s.r, this.s.w], key: (this.q as Partial<SplitQuery>).identity?.().key ?? `unknown ${newId()}` };
  }
  withConverter<U>(converter: Converter<U>): QueryRef<U>;
  withConverter(converter: null): QueryRef;
  withConverter<U>(converter: Converter<U> | null): QueryRef<U> {
    return typedQuery<QueryRef>(this, converter) as unknown as QueryRef<U>;
  }
  where(field: string, op: WhereOp, value: unknown): QueryRef;
  where(f: FilterShape): QueryRef;
  where(f: string | FilterShape, op?: WhereOp, value?: unknown): QueryRef {
    return new SplitQuery(this.s, typeof f === "string" ? this.q.where(f, op!, value) : this.q.where(f));
  }
  orderBy(field: string, direction?: "asc" | "desc"): QueryRef {
    return new SplitQuery(this.s, this.q.orderBy(field, direction));
  }
  limit(n: number): QueryRef {
    return new SplitQuery(this.s, this.q.limit(n));
  }
  limitToLast(n: number): QueryRef {
    return new SplitQuery(this.s, this.q.limitToLast(n));
  }
  startAfter(cursor: string | CursorDocument): QueryRef {
    return new SplitQuery(this.s, this.q.startAfter(cursor));
  }
  startAt(cursor: string | CursorDocument): QueryRef {
    return new SplitQuery(this.s, this.q.startAt(cursor));
  }
  endBefore(doc: CursorDocument): QueryRef {
    return new SplitQuery(this.s, this.q.endBefore(doc));
  }
  endAt(doc: CursorDocument): QueryRef {
    return new SplitQuery(this.s, this.q.endAt(doc));
  }
  async get(): Promise<QuerySnap> {
    return withRefs(await this.q.get(), (p) => this.s.doc(p));
  }
  aggregate<T extends Record<string, AggregateField>>(spec: T): Promise<{ data: AggregateSnapshot<T>["data"] }> {
    return this.q.aggregate(spec);
  }
  count(): Promise<number> {
    return this.q.count();
  }
  onSnapshot(next: (snap: QuerySnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe {
    return this.q.onSnapshot((s) => next(withRefs(s, (p) => this.s.doc(p))), error, opts);
  }
}

class SplitColl extends SplitQuery implements CollRef {
  constructor(
    s: Split,
    readonly path: string,
    q: CollRef,
  ) {
    super(s, q);
  }
  get id(): string {
    return (this.q as CollRef).id;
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
    return p === "" ? null : this.s.doc(p);
  }
  doc(id?: string): DocRef {
    return this.s.doc(`${this.path}/${id ?? newId()}`);
  }
}

class SplitBatch implements Batch {
  constructor(private readonly b: Batch) {}
  create(ref: DocRef<unknown>, data: unknown): this {
    this.b.create(writeRef(ref), plainData(ref, data));
    return this;
  }
  set(ref: DocRef<unknown>, data: unknown, opts?: SetOptions): this {
    this.b.set(writeRef(ref), plainData(ref, data, opts), opts);
    return this;
  }
  update(ref: DocRef<unknown>, fields: Data, opts?: WriteOptions): this {
    this.b.update(writeRef(ref), fields, opts);
    return this;
  }
  delete(ref: DocRef<unknown>, opts?: WriteOptions): this {
    this.b.delete(writeRef(ref), opts);
    return this;
  }
  commit(): Promise<unknown> {
    return this.b.commit();
  }
}

/** A transaction on the write store: its reads come from there too, so they are checked at commit. */
class SplitTx implements Tx {
  constructor(private readonly t: Tx) {}
  async get<T>(ref: DocRef<T>): Promise<DocSnap<T>> {
    return withRef(await this.t.get(writeRef(ref)), ref);
  }
  create(ref: DocRef<unknown>, data: unknown): this {
    this.t.create(writeRef(ref), plainData(ref, data));
    return this;
  }
  set(ref: DocRef<unknown>, data: unknown, opts?: SetOptions): this {
    this.t.set(writeRef(ref), plainData(ref, data, opts), opts);
    return this;
  }
  update(ref: DocRef<unknown>, fields: Data, opts?: WriteOptions): this {
    this.t.update(writeRef(ref), fields, opts);
    return this;
  }
  delete(ref: DocRef<unknown>, opts?: WriteOptions): this {
    this.t.delete(writeRef(ref), opts);
    return this;
  }
}
