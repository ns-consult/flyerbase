// liveSeam: a seam for pages that live longer than a switch. Its references
// and listeners follow the flags, a transaction stays on one side, and the
// writes that have no answer yet can be listed (README.md, "Long-lived pages").
import { FlyerbaseError, like, newId, placed, plainData, typedDocument, typedQuery, type Identity } from "@flyerbase/web";
import type { AggregateField, AggregateSnapshot, Converter, CursorDocument, FilterShape } from "@flyerbase/web";
import { route as routeOf, type Route, type SeamOptions, type Side } from "./seam.js";
import { isDocRef } from "./firestore.js";
import { above, withRef, withRefs } from "./refs.js";
import type { Batch, CollRef, Data, DataStore, DocChange, DocRef, DocSnap, ListenOptions, QueryRef, QuerySnap, SetOptions, Tx, Unsubscribe, WhereOp, WriteAck, WriteOptions } from "./store.js";

/** A write that has no answer yet. */
export interface OutstandingWrite {
  /** Undefined for a write that an earlier page left in the Flyerbase client's queue. */
  slice?: string;
  /** The side it was sent to. It is applied there or nowhere, whatever the flags say by now. */
  owner: Side;
  kind: "write" | "batch" | "transaction";
  paths: string[];
  /** When it was made. */
  since?: Date;
}

/**
 * A write was refused because of a switch, and nothing of it was applied. Make
 * it again: it then goes to the side that owns the slice now.
 */
export class RouteChangedError extends FlyerbaseError {
  constructor(
    /** The side that it was for. */
    readonly owner: Side,
    message: string,
    options?: { cause: unknown },
  ) {
    super(409, message);
    this.name = "RouteChangedError";
    if (options) this.cause = options.cause;
  }
}

export interface LiveSeamOptions extends SeamOptions {
  /**
   * Called when a write was applied by a side that no longer owned the slice.
   * Only the bridge brings it to the other side; without one, it is lost to
   * readers there. A server-side fence keeps this from happening.
   */
  onLateWrite?: (w: OutstandingWrite) => void;
}

export interface LiveSeam {
  /** The slice's store. It, and what is taken from it, can be kept for as long as the page lives. */
  store(slice: string): DataStore;
  route(slice: string): Route;
  /**
   * Reads the flags again and moves the listeners of slices whose reads have
   * moved. Call it when the flags change and when the page comes back to the
   * front. Any use of a slice does the same for that slice.
   */
  refresh(): void;
  /** The writes without an answer, of one slice or all, those of the Flyerbase client's offline queue included. */
  outstanding(slice?: string): Promise<OutstandingWrite[]>;
  /**
   * Resolves once one side has answered every write, those that an earlier
   * page left behind included. While the device is offline it waits.
   */
  settled(owner: Side): Promise<void>;
  /** Ends every listener. */
  close(): void;
}

/** liveSeam is seam with references and listeners that follow the flags. */
export function liveSeam(opts: LiveSeamOptions): LiveSeam {
  return new Live(opts);
}

interface Listener {
  slice: string;
  /** Moves it if it is on another side than the slice's reads. */
  follow(side: Side): void;
  stop(): void;
}

class Live implements LiveSeam {
  readonly listeners = new Set<Listener>();
  private readonly inFlight = new Map<OutstandingWrite, Promise<unknown>>();
  private readonly stores = new Map<string, LiveStore>();

  constructor(readonly opts: LiveSeamOptions) {}

  store(slice: string): DataStore {
    let s = this.stores.get(slice);
    if (!s) this.stores.set(slice, (s = new LiveStore(this, slice)));
    return s;
  }
  route(slice: string): Route {
    const r = routeOf(this.opts, slice);
    for (const l of [...this.listeners]) if (l.slice === slice) l.follow(r.read);
    return r;
  }
  refresh(): void {
    for (const slice of new Set([...this.listeners].map((l) => l.slice))) this.route(slice);
  }
  close(): void {
    for (const l of [...this.listeners]) l.stop();
  }

  async outstanding(slice?: string): Promise<OutstandingWrite[]> {
    const mine = [...this.inFlight.keys()];
    const known = new Set(mine.filter((w) => w.owner === "flyerbase").flatMap((w) => w.paths));
    const queued = (await this.opts.flyerbase.pendingWrites?.()) ?? [];
    const left = queued.filter((w) => !known.has(w.path)).map((w): OutstandingWrite => ({ owner: "flyerbase", kind: "write", paths: [w.path] }));
    return [...mine.map((w) => ({ ...w, paths: [...w.paths] })), ...left].filter((w) => slice === undefined || w.slice === undefined || w.slice === slice);
  }

  async settled(owner: Side): Promise<void> {
    for (;;) {
      const mine = [...this.inFlight].filter(([w]) => w.owner === owner).map(([, p]) => p);
      await Promise.allSettled(mine);
      const s = this.opts[owner];
      await s.waitForPendingWrites?.();
      const queued = (await s.pendingWrites?.()) ?? [];
      if (queued.length > 0) {
        await s.flushPendingWrites?.();
        if (((await s.pendingWrites?.()) ?? []).length > 0) await new Promise((r) => setTimeout(r, 500));
      } else if (![...this.inFlight.keys()].some((w) => w.owner === owner)) return;
    }
  }

  /**
   * Refuses a write to a document that has an earlier write without an answer
   * on the other side: that one could arrive later and win.
   */
  mayWrite(owner: Side, paths: Iterable<string>): void {
    const ps = new Set(paths);
    for (const w of this.inFlight.keys()) {
      const p = w.owner === owner ? undefined : w.paths.find((p) => ps.has(p));
      if (p !== undefined) throw new RouteChangedError(owner, `${p}: an earlier write to ${w.owner} has no answer yet; wait for settled("${w.owner}")`);
    }
  }

  /** Sends a write to its owner and keeps it on the list until it has an answer. */
  async track<T>(w: OutstandingWrite & { slice: string }, slices: Iterable<string>, send: () => Promise<T>): Promise<T> {
    const moved = () => [...slices].some((s) => this.route(s).write !== w.owner);
    const sent = send();
    this.inFlight.set(w, sent);
    try {
      const out = await sent;
      if (moved()) this.opts.onLateWrite?.({ ...w, paths: [...w.paths] });
      return out;
    } catch (e) {
      // The fence refused it: nothing was written.
      if (e instanceof FlyerbaseError && e.status === 403 && moved()) {
        throw new RouteChangedError(w.owner, `${w.paths.join(", ")}: ${w.owner} refused the write, and no longer owns ${w.slice}`, { cause: e });
      }
      throw e;
    } finally {
      this.inFlight.delete(w);
    }
  }
}

const trim = (p: string) => p.replace(/^\/+|\/+$/g, "");

class LiveStore implements DataStore {
  constructor(
    readonly live: Live,
    readonly slice: string,
  ) {}
  reads(): DataStore {
    return this.live.opts[this.live.route(this.slice).read];
  }
  doc(path: string): DocRef {
    return new LiveDoc(this, trim(path));
  }
  collection(path: string): CollRef {
    const p = trim(path);
    return new LiveColl(this, p, (s) => s.collection(p));
  }
  collectionGroup(id: string): QueryRef {
    return new LiveQuery(this, (s) => s.collectionGroup(id));
  }
  batch(): Batch {
    return new LiveBatch(this);
  }
  /**
   * Runs on the side that owns the slice when it starts, retries included. If
   * the slice moves before the commit, it fails with a RouteChangedError and
   * writes nothing.
   */
  async runTransaction<T>(fn: (tx: Tx) => Promise<T>): Promise<T> {
    const owner = this.live.route(this.slice).write;
    const store = this.live.opts[owner];
    const slices = new Set([this.slice]);
    const w = { slice: this.slice, owner, kind: "transaction" as const, paths: [] as string[], since: new Date() };
    return this.live.track(w, slices, () =>
      store.runTransaction(async (t) => {
        w.paths.length = 0;
        const out = await fn(new LiveTx(this.live, t, store, owner, slices, w.paths));
        // The last moment before the commit.
        owned(this.live, owner, slices);
        return out;
      }),
    );
  }
  listen<S>(open: (s: DataStore, next: (snap: S) => void, error: (e: Error) => void) => Unsubscribe, next: (snap: S) => void, error: ((e: Error) => void) | undefined, moved: (last: S, snap: S) => S): Unsubscribe {
    const { live, slice } = this;
    let side: Side | undefined;
    let unsubscribe: Unsubscribe | undefined;
    let last: S | undefined;
    let current: object | undefined;
    const release = () => {
      const u = unsubscribe;
      unsubscribe = undefined;
      u?.();
    };
    const l: Listener = {
      slice,
      follow(to) {
        if (to === side) return;
        release();
        side = to;
        // The callbacks of an earlier subscription are dropped, however late they come.
        const own = {};
        current = own;
        let first = last !== undefined;
        const u = open(
          live.opts[to],
          (snap) => {
            if (current !== own) return;
            const out = first ? moved(last!, snap) : snap;
            first = false;
            last = snap;
            next(out);
          },
          // The listener stays: the next switch starts it again.
          (e) => {
            if (current === own) error?.(e);
          },
        );
        // A callback may have moved or stopped it while it was opening.
        if (current === own) unsubscribe = u;
        else u();
      },
      stop() {
        current = undefined;
        live.listeners.delete(l);
        release();
      },
    };
    live.listeners.add(l);
    live.route(slice);
    return () => l.stop();
  }
}

/** Refuses a write if a slice that it touches isn't owner's any more. */
function owned(live: Live, owner: Side, slices: Iterable<string>): void {
  for (const s of slices) {
    const now = live.route(s).write;
    if (now !== owner) throw new RouteChangedError(owner, `writes of ${s} go to ${now}, and this one was for ${owner}`);
  }
}

class LiveDoc implements DocRef {
  constructor(
    readonly store: LiveStore,
    readonly path: string,
  ) {}
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  withConverter<U>(converter: Converter<U>): DocRef<U>;
  withConverter(converter: null): DocRef;
  withConverter<U>(converter: Converter<U> | null): DocRef<U> {
    return typedDocument<DocRef>(this, converter) as unknown as DocRef<U>;
  }
  /** @internal What refEqual() and queryEqual() compare. */
  identity(): Identity {
    return { stores: [this.store], key: `doc ${this.path}` };
  }
  get parent(): CollRef {
    return this.store.collection(above(this.path));
  }
  collection(path: string): CollRef {
    return this.store.collection(`${this.path}/${trim(path)}`);
  }
  async get(): Promise<DocSnap> {
    return withRef(await this.store.reads().doc(this.path).get(), this);
  }
  private async write(send: (r: DocRef) => Promise<WriteAck>): Promise<WriteAck> {
    const { live, slice } = this.store;
    const owner = live.route(slice).write;
    live.mayWrite(owner, [this.path]);
    return live.track({ slice, owner, kind: "write", paths: [this.path], since: new Date() }, [slice], () => send(live.opts[owner].doc(this.path)));
  }
  create(data: Data): Promise<WriteAck> {
    return this.write((r) => r.create(data));
  }
  set(data: Data, opts?: SetOptions): Promise<WriteAck> {
    return this.write((r) => r.set(data, opts));
  }
  update(fields: Data, opts?: WriteOptions): Promise<WriteAck> {
    return this.write((r) => r.update(fields, opts));
  }
  delete(opts?: WriteOptions): Promise<WriteAck> {
    return this.write((r) => r.delete(opts));
  }
  onSnapshot(next: (snap: DocSnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe {
    return this.store.listen<DocSnap>((s, n, e) => s.doc(this.path).onSnapshot(n, e, opts), (s) => next(withRef(s, this)), error, (_, snap) => snap);
  }
}

class LiveQuery implements QueryRef {
  constructor(
    protected readonly store: LiveStore,
    private readonly on: (s: DataStore) => QueryRef,
  ) {}
  /** @internal What queryEqual() compares: the query as one of the sides has it. */
  identity(): Identity {
    const q = this.on(this.store.live.opts.flyerbase) as Partial<LiveQuery>;
    return { stores: [this.store], key: q.identity?.().key ?? `unknown ${newId()}` };
  }
  private with(step: (q: QueryRef) => QueryRef): QueryRef {
    return new LiveQuery(this.store, (s) => step(this.on(s)));
  }
  withConverter<U>(converter: Converter<U>): QueryRef<U>;
  withConverter(converter: null): QueryRef;
  withConverter<U>(converter: Converter<U> | null): QueryRef<U> {
    return typedQuery<QueryRef>(this, converter) as unknown as QueryRef<U>;
  }
  where(field: string, op: WhereOp, value: unknown): QueryRef;
  where(f: FilterShape): QueryRef;
  where(f: string | FilterShape, op?: WhereOp, value?: unknown): QueryRef {
    return this.with((q) => (typeof f === "string" ? q.where(f, op!, value) : q.where(f)));
  }
  orderBy(field: string, direction?: "asc" | "desc"): QueryRef {
    return this.with((q) => q.orderBy(field, direction));
  }
  limit(n: number): QueryRef {
    return this.with((q) => q.limit(n));
  }
  limitToLast(n: number): QueryRef {
    return this.with((q) => q.limitToLast(n));
  }
  startAfter(cursor: string | CursorDocument): QueryRef {
    return this.with((q) => q.startAfter(cursor));
  }
  startAt(cursor: string | CursorDocument): QueryRef {
    return this.with((q) => q.startAt(cursor));
  }
  endBefore(doc: CursorDocument): QueryRef {
    return this.with((q) => q.endBefore(doc));
  }
  endAt(doc: CursorDocument): QueryRef {
    return this.with((q) => q.endAt(doc));
  }
  async get(): Promise<QuerySnap> {
    return withRefs(await this.on(this.store.reads()).get(), (p) => this.store.doc(p));
  }
  async aggregate<T extends Record<string, AggregateField>>(spec: T): Promise<{ data: AggregateSnapshot<T>["data"] }> {
    return this.on(this.store.reads()).aggregate(spec);
  }
  async count(): Promise<number> {
    return this.on(this.store.reads()).count();
  }
  onSnapshot(next: (snap: QuerySnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe {
    return this.store.listen<QuerySnap>((s, n, e) => this.on(s).onSnapshot(n, e, opts), (s) => next(withRefs(s, (p) => this.store.doc(p))), error, since);
  }
}

class LiveColl extends LiveQuery implements CollRef {
  constructor(
    store: LiveStore,
    readonly path: string,
    on: (s: DataStore) => CollRef,
  ) {
    super(store, on);
  }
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
    return p === "" ? null : this.store.doc(p);
  }
  doc(id?: string): DocRef {
    return this.store.doc(`${this.path}/${id ?? newId()}`);
  }
}

/**
 * The first snapshot from the new side, with the changes since the last one
 * from the old side: otherwise every document would be "added" again.
 */
function since(last: QuerySnap, snap: QuerySnap): QuerySnap {
  const before = new Map(last.docs.map((d) => [d.path, d]));
  const now = new Set(snap.docs.map((d) => d.path));
  const changes: Omit<DocChange, "oldIndex" | "newIndex">[] = last.docs.filter((d) => !now.has(d.path)).map((doc) => ({ type: "removed", doc }));
  for (const doc of snap.docs) {
    const old = before.get(doc.path);
    if (!old) changes.push({ type: "added", doc });
    else if (stable(old.data()) !== stable(doc.data())) changes.push({ type: "modified", doc });
  }
  return like(snap, { changes: placed(changes, last.docs, snap.docs) });
}

/** JSON with sorted keys, and references by their path. */
const stable = (v: unknown) => JSON.stringify(v, (_, x: unknown) => (isDocRef(x) ? { $reference: x.path } : x !== null && typeof x === "object" && !Array.isArray(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => (a < b ? -1 : 1))) : x));

function liveRef(live: Live, ref: DocRef<unknown>): LiveDoc {
  if (ref instanceof LiveDoc && ref.store.live === live) return ref;
  throw new Error(`${ref.path}: a reference from another store; use this seam's doc()`);
}

/** Collects its writes, and sends them all to the side that owns the slice at commit. */
class LiveBatch implements Batch {
  private readonly ops: { ref: LiveDoc; add: (b: Batch, r: DocRef) => unknown }[] = [];
  private committed = false;
  constructor(private readonly store: LiveStore) {}
  private op(ref: DocRef<unknown>, add: (b: Batch, r: DocRef) => unknown): this {
    if (this.committed) throw new Error("the batch was committed");
    this.ops.push({ ref: liveRef(this.store.live, ref), add });
    return this;
  }
  create(ref: DocRef<unknown>, data: unknown): this {
    const plain = plainData(ref, data);
    return this.op(ref, (b, r) => b.create(r, plain));
  }
  set(ref: DocRef<unknown>, data: unknown, opts?: SetOptions): this {
    const plain = plainData(ref, data, opts);
    return this.op(ref, (b, r) => b.set(r, plain, opts));
  }
  update(ref: DocRef<unknown>, fields: Data, opts?: WriteOptions): this {
    return this.op(ref, (b, r) => b.update(r, fields, opts));
  }
  delete(ref: DocRef<unknown>, opts?: WriteOptions): this {
    return this.op(ref, (b, r) => b.delete(r, opts));
  }
  async commit(): Promise<unknown> {
    if (this.committed) throw new Error("the batch was committed");
    const { live, slice } = this.store;
    const owner = live.route(slice).write;
    const slices = new Set([slice, ...this.ops.map((o) => o.ref.store.slice)]);
    const paths = [...new Set(this.ops.map((o) => o.ref.path))];
    owned(live, owner, slices);
    live.mayWrite(owner, paths);
    // A batch that was refused above can be committed later.
    this.committed = true;
    const store = live.opts[owner];
    return live.track({ slice, owner, kind: "batch", paths, since: new Date() }, slices, async () => {
      const b = store.batch();
      for (const o of this.ops) o.add(b, store.doc(o.ref.path));
      return b.commit();
    });
  }
}

/** A transaction on one side: reads and writes both go there, whatever the flags say meanwhile. */
class LiveTx implements Tx {
  constructor(
    private readonly live: Live,
    private readonly t: Tx,
    private readonly on: DataStore,
    private readonly owner: Side,
    private readonly slices: Set<string>,
    private readonly paths: string[],
  ) {}
  private ref(ref: DocRef<unknown>, write: boolean): DocRef {
    const r = liveRef(this.live, ref);
    this.slices.add(r.store.slice);
    if (write) {
      this.live.mayWrite(this.owner, [r.path]);
      if (!this.paths.includes(r.path)) this.paths.push(r.path);
    }
    return this.on.doc(r.path);
  }
  async get<T>(ref: DocRef<T>): Promise<DocSnap<T>> {
    return withRef(await this.t.get(this.ref(ref, false)), ref);
  }
  create(ref: DocRef<unknown>, data: unknown): this {
    this.t.create(this.ref(ref, true), plainData(ref, data));
    return this;
  }
  set(ref: DocRef<unknown>, data: unknown, opts?: SetOptions): this {
    this.t.set(this.ref(ref, true), plainData(ref, data, opts), opts);
    return this;
  }
  update(ref: DocRef<unknown>, fields: Data, opts?: WriteOptions): this {
    this.t.update(this.ref(ref, true), fields, opts);
    return this;
  }
  delete(ref: DocRef<unknown>, opts?: WriteOptions): this {
    this.t.delete(this.ref(ref, true), opts);
    return this;
  }
}
