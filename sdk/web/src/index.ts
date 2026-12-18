// Flyerbase web SDK: a client for the Data API and the realtime gateway.
// See sdk/web/README.md.

import { readEvents } from "./sse.js";

export type Data = { [field: string]: unknown };

export type TokenSource = string | undefined | (() => string | undefined | Promise<string | undefined>);

export interface FlyerbaseOptions {
  /** Base URL of the Data API, e.g. https://api.example.com. */
  url: string;
  /**
   * Base URL of the realtime gateway. Defaults to url: the edge routes
   * /v1/listen to the gateway.
   */
  realtimeUrl?: string;
  /** The caller's bearer token, or a function that returns a fresh one. */
  token?: TokenSource;
  /** fetch to use; defaults to the global one. */
  fetch?: typeof fetch;
}

/** An error from the Data API, with its HTTP status. */
export class FlyerbaseError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
    this.name = "FlyerbaseError";
  }
  /** The write lost to a concurrent one, or a read in a transaction moved. */
  get conflict(): boolean {
    return this.status === 409;
  }
}

/** The result of a write. version is the document's new version. */
export interface WriteResult {
  path: string;
  version: number;
  eventId: string;
  rulesetRevision: string;
}

export interface WriteOptions {
  /** The version the document must have (0: it must not exist). */
  ifVersion?: number;
}

export class DocumentSnapshot {
  constructor(
    readonly path: string,
    private readonly fields: Data | undefined,
    /** The document's version: the log sequence of its last change; 0 if it does not exist. */
    readonly version: number,
  ) {}
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  get exists(): boolean {
    return this.fields !== undefined;
  }
  data(): Data | undefined {
    return this.fields === undefined ? undefined : structuredClone(this.fields);
  }
  get(field: string): unknown {
    let cur: unknown = this.fields;
    for (const seg of field.split(".")) {
      if (cur === null || typeof cur !== "object") return undefined;
      cur = (cur as Data)[seg];
    }
    return cur;
  }
}

export type ChangeType = "added" | "modified" | "removed";

export interface DocumentChange {
  type: ChangeType;
  doc: DocumentSnapshot;
}

export class QuerySnapshot {
  constructor(
    readonly docs: DocumentSnapshot[],
    /** The log sequence the results are consistent with. */
    readonly readAt: number,
    /** Changes since the previous snapshot of a listener; all added for the first. */
    readonly changes: DocumentChange[],
    /** Cursor for the next page, for get(). */
    readonly nextCursor?: string,
  ) {}
  get size(): number {
    return this.docs.length;
  }
  get empty(): boolean {
    return this.docs.length === 0;
  }
}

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

interface QueryJSON {
  collection: string;
  where?: { field: string; op: WhereOp; value: unknown }[];
  orderBy?: { field: string; direction: "asc" | "desc" }[];
  limit?: number;
  startAt?: string;
  startAfter?: string;
}

interface DocJSON {
  path: string;
  data: Data;
  version: number;
}

const toSnapshot = (d: DocJSON) => new DocumentSnapshot(d.path, d.data, d.version);

/** A Flyerbase database. */
export class Flyerbase {
  readonly url: string;
  readonly realtimeUrl: string;
  private readonly token: TokenSource;
  private readonly fetchFn: typeof fetch;

  constructor(opts: FlyerbaseOptions) {
    this.url = opts.url.replace(/\/+$/, "");
    this.realtimeUrl = (opts.realtimeUrl ?? opts.url).replace(/\/+$/, "");
    this.token = opts.token;
    this.fetchFn = opts.fetch ?? globalThis.fetch.bind(globalThis);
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
    for (let i = 1; ; i++) {
      const tx = new Transaction(this);
      const out = await fn(tx);
      try {
        await tx.commit();
        return out;
      } catch (e) {
        if (!(e instanceof FlyerbaseError) || !e.conflict || i >= attempts) throw e;
        await sleep(Math.min(50 * 2 ** i, 1000) * Math.random());
      }
    }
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
    const json = text ? JSON.parse(text) : undefined;
    if (!res.ok) throw new FlyerbaseError(res.status, json?.error ?? res.statusText);
    return json as T;
  }

  /** @internal */
  get fetcher(): typeof fetch {
    return this.fetchFn;
  }
}

export class DocumentReference {
  constructor(
    readonly db: Flyerbase,
    readonly path: string,
  ) {}
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  get parent(): CollectionReference {
    return new CollectionReference(this.db, this.path.slice(0, this.path.lastIndexOf("/")));
  }

  /**
   * Reads the document. minVersion waits until the projection has caught
   * up with that version, for reading your own writes.
   */
  async get(opts: { minVersion?: number } = {}): Promise<DocumentSnapshot> {
    const q = opts.minVersion ? `?minVersion=${opts.minVersion}` : "";
    try {
      return toSnapshot(await this.db.request<DocJSON>("GET", `/v1/documents/${encodePath(this.path)}${q}`));
    } catch (e) {
      if (e instanceof FlyerbaseError && e.status === 404) return new DocumentSnapshot(this.path, undefined, 0);
      throw e;
    }
  }

  /** Creates the document; fails with 409 if it exists. */
  create(data: Data): Promise<WriteResult> {
    return this.db.request("POST", `/v1/documents/${encodePath(this.path)}`, data);
  }

  /** Writes the whole document, creating it if needed. */
  set(data: Data, opts: WriteOptions = {}): Promise<WriteResult> {
    return this.db.request("PUT", `/v1/documents/${encodePath(this.path)}`, data, ifMatch(opts));
  }

  /** Changes the given fields (dotted paths allowed); the document must exist. */
  update(fields: Data, opts: WriteOptions = {}): Promise<WriteResult> {
    const mask = Object.keys(fields).join(",");
    return this.db.request(
      "PATCH",
      `/v1/documents/${encodePath(this.path)}?updateMask=${encodeURIComponent(mask)}`,
      fields,
      ifMatch(opts),
    );
  }

  delete(opts: WriteOptions = {}): Promise<WriteResult> {
    return this.db.request("DELETE", `/v1/documents/${encodePath(this.path)}`, undefined, ifMatch(opts));
  }

  /** Listens to the document. The first call has the current state. */
  onSnapshot(next: (snap: DocumentSnapshot) => void, error?: (e: Error) => void): Unsubscribe {
    let current = new DocumentSnapshot(this.path, undefined, 0);
    return listen(this.db, `doc=${encodeURIComponent(this.path)}`, {
      snapshot: (docs, readAt) => {
        current = docs[0] ?? new DocumentSnapshot(this.path, undefined, readAt);
        next(current);
      },
      change: (c, _seq, _i, more) => {
        if (more) return;
        current = c.type === "removed" ? new DocumentSnapshot(this.path, undefined, c.doc.version) : c.doc;
        next(current);
      },
      error,
    });
  }
}

export class Query {
  constructor(
    readonly db: Flyerbase,
    protected readonly q: QueryJSON,
  ) {}

  where(field: string, op: WhereOp, value: unknown): Query {
    return new Query(this.db, { ...this.q, where: [...(this.q.where ?? []), { field, op, value }] });
  }
  orderBy(field: string, direction: "asc" | "desc" = "asc"): Query {
    return new Query(this.db, { ...this.q, orderBy: [...(this.q.orderBy ?? []), { field, direction }] });
  }
  limit(n: number): Query {
    return new Query(this.db, { ...this.q, limit: n });
  }
  /** Continues after a page: pass a QuerySnapshot's nextCursor. */
  startAfter(cursor: string): Query {
    return new Query(this.db, { ...this.q, startAt: undefined, startAfter: cursor });
  }
  startAt(cursor: string): Query {
    return new Query(this.db, { ...this.q, startAfter: undefined, startAt: cursor });
  }

  /** The query as the Data API takes it. */
  toJSON(): QueryJSON {
    return structuredClone(this.q);
  }

  async get(opts: { minVersion?: number } = {}): Promise<QuerySnapshot> {
    const res = await this.db.request<{ documents: DocJSON[]; readAt: number; nextCursor?: string }>(
      "POST",
      "/v1/query",
      { ...this.q, minVersion: opts.minVersion },
    );
    const docs = res.documents.map(toSnapshot);
    return new QuerySnapshot(
      docs,
      res.readAt,
      docs.map((doc) => ({ type: "added", doc })),
      res.nextCursor,
    );
  }

  /**
   * Listens to the query. The gateway keeps the query's limit window: a
   * document that falls out of it arrives as removed, the next one as added.
   */
  onSnapshot(next: (snap: QuerySnapshot) => void, error?: (e: Error) => void): Unsubscribe {
    let docs: DocumentSnapshot[] = [];
    let pending: { change: DocumentChange; newIndex: number }[] = [];
    return listen(this.db, `query=${encodeURIComponent(JSON.stringify(this.q))}`, {
      snapshot: (d, at) => {
        docs = d;
        pending = [];
        next(new QuerySnapshot(docs.slice(), at, docs.map((doc) => ({ type: "added", doc }))));
      },
      change: (c, at, newIndex, more) => {
        pending.push({ change: c, newIndex });
        if (more) return;
        // Apply the event's changes together: take every changed document
        // out, then insert the others at their new positions in order.
        const changed = new Set(pending.map((p) => p.change.doc.path));
        docs = docs.filter((d) => !changed.has(d.path));
        for (const p of pending.filter((p) => p.change.type !== "removed").sort((a, b) => a.newIndex - b.newIndex)) {
          docs.splice(p.newIndex, 0, p.change.doc);
        }
        const changes = pending.map((p) => p.change);
        pending = [];
        next(new QuerySnapshot(docs.slice(), at, changes));
      },
      error,
    });
  }
}

export class CollectionReference extends Query {
  constructor(
    db: Flyerbase,
    readonly path: string,
  ) {
    super(db, { collection: path });
  }
  get id(): string {
    return this.path.slice(this.path.lastIndexOf("/") + 1);
  }
  doc(id?: string): DocumentReference {
    return new DocumentReference(this.db, `${this.path}/${id ?? newId()}`);
  }
}

interface BatchWriteJSON {
  op: "create" | "set" | "update" | "delete";
  path: string;
  data?: Data;
  updateMask?: string[];
  ifVersion?: number;
}

export interface CommitResult {
  transactionId: string;
  writes: WriteResult[];
}

export class WriteBatch {
  protected writes: BatchWriteJSON[] = [];
  constructor(protected readonly db: Flyerbase) {}

  create(ref: DocumentReference, data: Data): this {
    this.writes.push({ op: "create", path: ref.path, data });
    return this;
  }
  set(ref: DocumentReference, data: Data, opts: WriteOptions = {}): this {
    this.writes.push({ op: "set", path: ref.path, data, ifVersion: opts.ifVersion });
    return this;
  }
  update(ref: DocumentReference, fields: Data, opts: WriteOptions = {}): this {
    this.writes.push({ op: "update", path: ref.path, data: fields, updateMask: Object.keys(fields), ifVersion: opts.ifVersion });
    return this;
  }
  delete(ref: DocumentReference, opts: WriteOptions = {}): this {
    this.writes.push({ op: "delete", path: ref.path, ifVersion: opts.ifVersion });
    return this;
  }
  commit(): Promise<CommitResult> {
    return this.db.request("POST", "/v1/batch", { writes: this.writes });
  }
}

/**
 * A transaction: reads record the version they saw, and the writes commit
 * only if none of those documents changed since.
 */
export class Transaction extends WriteBatch {
  private readonly reads = new Map<string, number>();

  async get(ref: DocumentReference): Promise<DocumentSnapshot> {
    if (this.writes.length > 0) throw new Error("read every document before the first write");
    const snap = await ref.get();
    this.reads.set(ref.path, snap.version);
    return snap;
  }

  /** @internal */
  override commit(): Promise<CommitResult> {
    const reads = [...this.reads].map(([path, version]) => ({ path, version }));
    return this.db.request("POST", "/v1/transactions/commit", { reads, writes: this.writes });
  }
}

interface ListenHandlers {
  snapshot(docs: DocumentSnapshot[], readAt: number): void;
  change(c: DocumentChange, seq: number, newIndex: number, more: boolean): void;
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
          throw new FlyerbaseError(res.status, msg);
        }
        backoff = 250;
        for await (const ev of readEvents(res.body)) {
          const data = JSON.parse(ev.data);
          switch (ev.event) {
            case "snapshot":
              lastId = ev.id;
              h.snapshot((data.documents as DocJSON[]).map(toSnapshot), data.readAt);
              break;
            case "change":
              lastId = ev.id;
              h.change(
                {
                  type: data.type,
                  doc: new DocumentSnapshot(data.path, data.type === "removed" ? undefined : data.data, data.version),
                },
                Number(ev.id),
                data.newIndex ?? -1,
                data.more === true,
              );
              break;
            case "sync":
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
        if (e instanceof FlyerbaseError && e.status >= 400 && e.status < 500) {
          h.error?.(e);
          return; // retrying will not help
        }
      }
      if (ctl.signal.aborted) return;
      await sleep(backoff);
      backoff = Math.min(backoff * 2, 10_000);
    }
  };
  void run();
  return () => ctl.abort();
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
