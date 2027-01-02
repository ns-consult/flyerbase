// The data surface an app's seam module codes against. @flyerbase/web's
// Flyerbase client satisfies it as is, and firestoreAdapter provides it over
// firebase/firestore, so call sites stay the same while a slice moves.
import type { AggregateField, AggregateSnapshot, Converter, Data, CursorDocument, FilterShape, PartialWithFieldValue, SetOptions, Unsubscribe, WhereOp, WithFieldValue, WriteOptions } from "@flyerbase/web";

export type { Converter, Data, PartialWithFieldValue, WithFieldValue, SetOptions, Unsubscribe, WhereOp, WriteOptions };

export interface DocSnap<T = Data> {
  readonly path: string;
  readonly id: string;
  readonly exists: boolean;
  /**
   * Flyerbase: the log sequence of the document's last change. Firestore:
   * 1 when it exists, 0 when not (the web SDK has no update time).
   */
  readonly version: number;
  readonly fromCache: boolean;
  readonly hasPendingWrites: boolean;
  /** The document itself, in the store that the snapshot came from; of a seam's, the seam's. */
  readonly ref: DocRef<T>;
  data(): T | undefined;
  get(field: string): unknown;
}

export interface DocChange<T = Data> {
  type: "added" | "modified" | "removed";
  doc: DocSnap<T>;
  /** Where the document was in the list, once the changes before this one are applied; -1 if it is new. */
  oldIndex: number;
  /** Where it goes then, with itself taken out; -1 if it was removed. */
  newIndex: number;
}

export interface QuerySnap<T = Data> {
  readonly docs: DocSnap<T>[];
  readonly changes: DocChange<T>[];
  /** Pass to startAfter for the next page. */
  readonly nextCursor?: string;
  readonly size: number;
  readonly empty: boolean;
  readonly fromCache: boolean;
  forEach(fn: (doc: DocSnap<T>) => void): void;
}

export interface WriteAck {
  path: string;
  version: number;
}

export interface ListenOptions {
  includeMetadataChanges?: boolean;
}

export interface DocRef<T = Data> {
  readonly path: string;
  readonly id: string;
  /** The collection that it is in. */
  readonly parent: CollRef<T>;
  /** The same document with an app's own objects for data, as Firebase's withConverter; null takes the converter away. */
  withConverter<U>(converter: Converter<U>): DocRef<U>;
  withConverter(converter: null): DocRef;
  /** A collection under the document, such as a post's comments. */
  collection(path: string): CollRef;
  get(): Promise<DocSnap<T>>;
  create(data: WithFieldValue<T>): Promise<WriteAck>;
  /** With merge, only the fields that the data has; the document is created if it isn't there. */
  set(data: WithFieldValue<T>): Promise<WriteAck>;
  set(data: PartialWithFieldValue<T>, opts: SetOptions | undefined): Promise<WriteAck>;
  update(fields: Data, opts?: WriteOptions): Promise<WriteAck>;
  delete(opts?: WriteOptions): Promise<WriteAck>;
  onSnapshot(next: (snap: DocSnap<T>) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe;
}

export interface QueryRef<T = Data> {
  /** The same query with an app's own objects for data; null takes the converter away. */
  withConverter<U>(converter: Converter<U>): QueryRef<U>;
  withConverter(converter: null): QueryRef;
  where(field: string, op: WhereOp, value: unknown): QueryRef<T>;
  /** A filter from @flyerbase/web's or(), and() or filter(). */
  where(f: FilterShape): QueryRef<T>;
  orderBy(field: string, direction?: "asc" | "desc"): QueryRef<T>;
  limit(n: number): QueryRef<T>;
  /** At most the last n matches, in the query's order. Needs an orderBy(). */
  limitToLast(n: number): QueryRef<T>;
  /** cursor is a page's nextCursor, or the last document that you have. */
  startAfter(cursor: string | CursorDocument): QueryRef<T>;
  startAt(cursor: string | CursorDocument): QueryRef<T>;
  /** Only the matches before a document, without a limit() or with limitToLast(). */
  endBefore(doc: CursorDocument): QueryRef<T>;
  endAt(doc: CursorDocument): QueryRef<T>;
  get(): Promise<QuerySnap<T>>;
  /** Aggregations from @flyerbase/web's count(), sum() and average(), computed by the store. */
  aggregate<T extends Record<string, AggregateField>>(spec: T): Promise<{ data: AggregateSnapshot<T>["data"] }>;
  count(): Promise<number>;
  onSnapshot(next: (snap: QuerySnap<T>) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe;
}

export interface CollRef<T = Data> extends QueryRef<T> {
  withConverter<U>(converter: Converter<U>): CollRef<U>;
  withConverter(converter: null): CollRef;
  /** Writes a new document with a name of its own, and gives its reference. */
  add(data: WithFieldValue<T>): Promise<DocRef<T>>;
  readonly id: string;
  readonly path: string;
  /** The document that the collection is under; null at the top. */
  readonly parent: DocRef | null;
  doc(id?: string): DocRef<T>;
}

export interface Batch {
  create<T>(ref: DocRef<T>, data: WithFieldValue<T>): this;
  set<T>(ref: DocRef<T>, data: WithFieldValue<T>): this;
  set<T>(ref: DocRef<T>, data: PartialWithFieldValue<T>, opts: SetOptions | undefined): this;
  update<T>(ref: DocRef<T>, fields: Data, opts?: WriteOptions): this;
  delete<T>(ref: DocRef<T>, opts?: WriteOptions): this;
  commit(): Promise<unknown>;
}

export interface Tx {
  get<T>(ref: DocRef<T>): Promise<DocSnap<T>>;
  create<T>(ref: DocRef<T>, data: WithFieldValue<T>): this;
  set<T>(ref: DocRef<T>, data: WithFieldValue<T>): this;
  set<T>(ref: DocRef<T>, data: PartialWithFieldValue<T>, opts: SetOptions | undefined): this;
  update<T>(ref: DocRef<T>, fields: Data, opts?: WriteOptions): this;
  delete<T>(ref: DocRef<T>, opts?: WriteOptions): this;
}

/** What a seam module hands out: a Flyerbase client, a firestoreAdapter, or a seam store. */
export interface DataStore {
  doc(path: string): DocRef;
  collection(path: string): CollRef;
  /** Every collection whose last path segment is id, at any depth. */
  collectionGroup(id: string): QueryRef;
  batch(): Batch;
  runTransaction<T>(fn: (tx: Tx) => Promise<T>): Promise<T>;
  /** Flyerbase with offlineWrites: the writes in its queue, */
  pendingWrites?(): Promise<{ path: string }[]>;
  /** and an attempt to send them now. */
  flushPendingWrites?(): Promise<void>;
  /** Firestore: resolves once the server has answered every write made before, those of an earlier page included. */
  waitForPendingWrites?(): Promise<void>;
}
