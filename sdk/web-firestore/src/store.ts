// The data surface an app's seam module codes against. @flyerbase/web's
// Flyerbase client satisfies it as is, and firestoreAdapter provides it over
// firebase/firestore, so call sites stay the same while a slice moves.
import type { AggregateField, AggregateSnapshot, Data, CursorDocument, FilterShape, SetOptions, Unsubscribe, WhereOp, WriteOptions } from "@flyerbase/web";

export type { Data, SetOptions, Unsubscribe, WhereOp, WriteOptions };

export interface DocSnap {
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
  readonly ref: DocRef;
  data(): Data | undefined;
  get(field: string): unknown;
}

export interface DocChange {
  type: "added" | "modified" | "removed";
  doc: DocSnap;
  /** Where the document was in the list, once the changes before this one are applied; -1 if it is new. */
  oldIndex: number;
  /** Where it goes then, with itself taken out; -1 if it was removed. */
  newIndex: number;
}

export interface QuerySnap {
  readonly docs: DocSnap[];
  readonly changes: DocChange[];
  /** Pass to startAfter for the next page. */
  readonly nextCursor?: string;
  readonly size: number;
  readonly empty: boolean;
  readonly fromCache: boolean;
  forEach(fn: (doc: DocSnap) => void): void;
}

export interface WriteAck {
  path: string;
  version: number;
}

export interface ListenOptions {
  includeMetadataChanges?: boolean;
}

export interface DocRef {
  readonly path: string;
  readonly id: string;
  /** The collection that it is in. */
  readonly parent: CollRef;
  /** A collection under the document, such as a post's comments. */
  collection(path: string): CollRef;
  get(): Promise<DocSnap>;
  create(data: Data): Promise<WriteAck>;
  /** With merge, only the fields that the data has; the document is created if it isn't there. */
  set(data: Data, opts?: SetOptions): Promise<WriteAck>;
  update(fields: Data, opts?: WriteOptions): Promise<WriteAck>;
  delete(opts?: WriteOptions): Promise<WriteAck>;
  onSnapshot(next: (snap: DocSnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe;
}

export interface QueryRef {
  where(field: string, op: WhereOp, value: unknown): QueryRef;
  /** A filter from @flyerbase/web's or(), and() or filter(). */
  where(f: FilterShape): QueryRef;
  orderBy(field: string, direction?: "asc" | "desc"): QueryRef;
  limit(n: number): QueryRef;
  /** At most the last n matches, in the query's order. Needs an orderBy(). */
  limitToLast(n: number): QueryRef;
  /** cursor is a page's nextCursor, or the last document that you have. */
  startAfter(cursor: string | CursorDocument): QueryRef;
  startAt(cursor: string | CursorDocument): QueryRef;
  /** Only the matches before a document, without a limit() or with limitToLast(). */
  endBefore(doc: CursorDocument): QueryRef;
  endAt(doc: CursorDocument): QueryRef;
  get(): Promise<QuerySnap>;
  /** Aggregations from @flyerbase/web's count(), sum() and average(), computed by the store. */
  aggregate<T extends Record<string, AggregateField>>(spec: T): Promise<{ data: AggregateSnapshot<T>["data"] }>;
  count(): Promise<number>;
  onSnapshot(next: (snap: QuerySnap) => void, error?: (e: Error) => void, opts?: ListenOptions): Unsubscribe;
}

export interface CollRef extends QueryRef {
  readonly id: string;
  readonly path: string;
  /** The document that the collection is under; null at the top. */
  readonly parent: DocRef | null;
  doc(id?: string): DocRef;
}

export interface Batch {
  create(ref: DocRef, data: Data): this;
  set(ref: DocRef, data: Data, opts?: SetOptions): this;
  update(ref: DocRef, fields: Data, opts?: WriteOptions): this;
  delete(ref: DocRef, opts?: WriteOptions): this;
  commit(): Promise<unknown>;
}

export interface Tx {
  get(ref: DocRef): Promise<DocSnap>;
  create(ref: DocRef, data: Data): this;
  set(ref: DocRef, data: Data, opts?: SetOptions): this;
  update(ref: DocRef, fields: Data, opts?: WriteOptions): this;
  delete(ref: DocRef, opts?: WriteOptions): this;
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
