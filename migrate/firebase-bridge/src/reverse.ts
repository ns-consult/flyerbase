// The reverse bridge: writes Flyerbase document changes back to Firestore
// for a slice whose writes have flipped, so old app builds keep seeing
// current data (docs/migrating-from-firebase.md, "6. Flip writes").
//
// It applies the same rule as the forward bridge: a change is applied only
// if it was committed later than the value the target holds. On the
// Firestore side the document and its ledger entry commit in one Firestore
// transaction. Structural types only, so this file needs no Firebase SDK.

import { Bytes, FlyerbaseError, GeoPoint, Timestamp, Transaction, decodeData, type Data, type Flyerbase } from "@flyerbase/web";
import { RefPath, timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import {
  Mirror,
  conflictCollection,
  decide,
  hashData,
  ledgerPath,
  normTime,
  type Change,
  type ConflictRecord,
  type Held,
  type LedgerEntry,
  type Outcome,
} from "./mirror.js";

/** The workload the forward bridge writes Flyerbase as: its changes are echoes here. */
export const bridgeWorkload = "workload:firebase-bridge";
/** The ledger origin of a Firestore value the reverse bridge copied back to Flyerbase. */
export const repairOrigin = "reverse-repair";

/** A Firestore DocumentSnapshot, as far as the reverse bridge reads it. */
export interface FsSnapshot {
  exists: boolean;
  data(): Record<string, unknown> | undefined;
  updateTime?: TimestampLike;
}

/** A Firestore Transaction, as far as the reverse bridge uses it. */
export interface FsTransaction {
  get(ref: unknown): Promise<FsSnapshot>;
  set(ref: unknown, data: Record<string, unknown>): unknown;
  delete(ref: unknown): unknown;
}

/** The parts of firebase-admin's Firestore the reverse bridge uses. */
export interface FsLike {
  doc(path: string): unknown;
  runTransaction<T>(fn: (tx: FsTransaction) => Promise<T>): Promise<T>;
}

export interface FirestoreMirrorOptions {
  firestore: FsLike;
  /**
   * Firestore's value constructors, such as firebase-admin's
   * `(s, n) => new Timestamp(s, n)` and `(lat, lng) => new GeoPoint(lat, lng)`.
   * Changes carry value types (ADR-0016), and these write them back as
   * Firestore types. Without them a timestamp is written as a Date (to the
   * millisecond) and a geopoint as a map.
   */
  values?: { timestamp(seconds: number, nanoseconds: number): unknown; geoPoint(latitude: number, longitude: number): unknown };
  /**
   * Turns a document's data into Firestore values, in place of the default
   * conversion from value types. It must undo toFlyerbase, or every
   * document hashes differently on the two sides.
   */
  toFirestore?: (path: string, data: Data) => Record<string, unknown>;
  /** Origins to drop. Default: the forward bridge's workload. */
  ignoreOrigins?: string[];
  /** Where losing changes are recorded, as in the forward bridge; usually the bridge's Flyerbase client. */
  conflicts?: Flyerbase;
}

/** What the Firestore side held, with the outcome. */
export interface FsResult {
  outcome: Outcome;
  held: Held;
  /** The data Firestore held, converted for Flyerbase; undefined when there was no document. */
  heldData?: Data;
}

/**
 * held on the Firestore side. A document that is still what the ledger
 * says was mirrored has the ledger's commit time. A document written
 * natively, by an old app build, has its own updateTime, which is a commit
 * time on the same scale. A native delete has no time left, so the
 * ledger's time stands in for it: a change made after the last mirrored
 * value wins over the delete.
 */
export function fsHeld(doc: FsSnapshot, ledger: LedgerEntry | undefined): Held {
  const hash = doc.exists ? hashData(toFlyerbase(doc.data() ?? {}) as Data) : "";
  if (ledger && ledger.hash === hash && ledger.deleted === !doc.exists) return { time: ledger.time, hash };
  if (doc.exists && doc.updateTime) return { time: timestampString(doc.updateTime), hash };
  if (!doc.exists && ledger) return { time: ledger.time, hash };
  return { hash };
}

/** FirestoreMirror applies changes to Firestore under the rule. */
export class FirestoreMirror {
  private readonly fs: FsLike;
  private readonly conv: (path: string, data: Data) => Record<string, unknown>;
  private readonly ignore: Set<string>;
  private readonly conflicts?: Flyerbase;

  constructor(opts: FirestoreMirrorOptions) {
    this.fs = opts.firestore;
    const v = opts.values;
    const out = (x: unknown): unknown => {
      if (x instanceof Timestamp) return v ? v.timestamp(x.seconds, x.nanoseconds) : x.toDate();
      if (x instanceof GeoPoint) return v ? v.geoPoint(x.latitude, x.longitude) : { latitude: x.latitude, longitude: x.longitude };
      if (x instanceof Bytes) return Buffer.from(x.toUint8Array());
      if (x instanceof RefPath) return this.fs.doc(x.path);
      if (Array.isArray(x)) return x.map(out);
      if (x !== null && typeof x === "object") return Object.fromEntries(Object.entries(x).map(([k, y]) => [k, out(y)]));
      return x;
    };
    this.conv = opts.toFirestore ?? ((_, d) => out(d) as Record<string, unknown>);
    this.ignore = new Set(opts.ignoreOrigins ?? [bridgeWorkload]);
    this.conflicts = opts.conflicts;
  }

  /**
   * apply writes the change and its ledger entry in one Firestore
   * transaction if it is newer than what Firestore holds. Firestore reruns
   * the transaction when a read document changed before the commit.
   */
  async apply(change: Change): Promise<FsResult> {
    if (this.ignore.has(change.origin)) return { outcome: "echo", held: { hash: "" } };
    const time = normTime(change.time);
    const hash = hashData(change.data);
    const ref = this.fs.doc(change.path);
    const lref = this.fs.doc(ledgerPath(change.path));
    const res = await this.fs.runTransaction(async (tx): Promise<FsResult> => {
      const doc = await tx.get(ref);
      const led = await tx.get(lref);
      const h = fsHeld(doc, led.exists ? (led.data() as unknown as LedgerEntry) : undefined);
      const heldData = doc.exists ? (toFlyerbase(doc.data() ?? {}) as Data) : undefined;
      const d = decide(h, time, hash);
      if (d !== "apply") return { outcome: d, held: h, heldData };
      if (change.data === null) {
        if (doc.exists) tx.delete(ref);
      } else {
        tx.set(ref, this.conv(change.path, change.data));
      }
      const entry: LedgerEntry = { path: change.path, time, origin: change.origin, hash, deleted: change.data === null };
      tx.set(lref, entry as unknown as Record<string, unknown>);
      return { outcome: "applied", held: h, heldData };
    });
    if (res.outcome === "conflict" && this.conflicts) {
      const c: ConflictRecord = {
        path: change.path, time, origin: change.origin, hash,
        deleted: change.data === null, heldTime: res.held.time ?? "", heldHash: res.held.hash,
      };
      await this.conflicts.collection(conflictCollection).doc().create(c as unknown as Data);
    }
    return res;
  }
}

/** A Flyerbase document.v1.* event, as the dispatcher delivers it. */
export interface DocumentEvent {
  type: string;
  /** documents/{path} */
  subject: string;
  /** The commit time, RFC 3339. */
  time: string;
  /** The log sequence, which is the document's version after the change. */
  sequence?: string | number;
  authtype?: string;
  authid?: string;
  /** types names the values of new that are not plain JSON (ADR-0016). */
  data?: { old?: Data; new?: Data; types?: Record<string, string> };
}

/** changeFromDocumentEvent turns a Flyerbase document event into a Change. */
export function changeFromDocumentEvent(e: DocumentEvent): Change {
  if (!e.subject?.startsWith("documents/")) throw new Error(`event subject ${JSON.stringify(e.subject)} is not a document`);
  // An erasure (ADR-0014) removes the document from the mirror too.
  const deleted = e.type.endsWith("document.v1.deleted") || e.type.endsWith("document.v1.erased");
  return {
    path: e.subject.slice("documents/".length),
    data: deleted ? null : decodeData(structuredClone(e.data?.new ?? {}), e.data?.types, (p) => new RefPath(p)),
    time: e.time,
    origin: `${e.authtype ?? "unknown"}:${e.authid ?? ""}`,
  };
}

export interface ReverseBridgeOptions {
  /** The bridge's Flyerbase client, signed in as the firebase-bridge workload. */
  db: Flyerbase;
  firestore: FirestoreMirror;
}

/**
 * ReverseBridge handles one Flyerbase document event: it mirrors the
 * change to Firestore, then makes the Flyerbase side agree on commit times.
 *
 * The forward bridge only knows commit times from the Flyerbase ledger, and
 * a native Flyerbase write is not in it, so it would win over any Firestore
 * change. The reverse bridge therefore adopts each native write into the
 * Flyerbase ledger with the event's time. And when Firestore already holds
 * a later native write, it copies that value back to Flyerbase through the
 * rule, in case the forward bridge saw it before the adoption. Both sides
 * then end at the later write.
 */
export class ReverseBridge {
  readonly db: Flyerbase;
  readonly firestore: FirestoreMirror;
  private readonly mirror: Mirror;

  constructor(opts: ReverseBridgeOptions) {
    this.db = opts.db;
    this.firestore = opts.firestore;
    this.mirror = new Mirror({ db: opts.db });
  }

  async handle(e: DocumentEvent): Promise<Outcome> {
    const change = changeFromDocumentEvent(e);
    const res = await this.firestore.apply(change);
    if (res.outcome === "echo") return "echo";
    const version = e.sequence === undefined ? undefined : Number(e.sequence);
    await this.adopt(change, version);
    if (res.outcome === "conflict" && res.held.time !== undefined && res.held.time > normTime(change.time)) {
      await this.mirror.apply({ path: change.path, data: res.heldData ?? null, time: res.held.time, origin: repairOrigin });
    }
    return res.outcome;
  }

  /**
   * adopt records a native Flyerbase write in the Flyerbase ledger, if the
   * document is still at the event's version. A later change has its own
   * event, so a moved document is left alone.
   */
  private async adopt(change: Change, version: number | undefined): Promise<void> {
    const time = normTime(change.time);
    const hash = hashData(change.data);
    const ref = this.db.doc(change.path);
    const lref = this.db.doc(ledgerPath(change.path));
    for (let attempt = 1; ; attempt++) {
      const tx = new Transaction(this.db);
      const led = await tx.get(lref);
      const doc = await tx.get(ref, { minVersion: version ?? led.version });
      if (change.data === null ? doc.exists : !doc.exists || (version !== undefined && doc.version !== version)) return;
      const cur = led.data() as LedgerEntry | undefined;
      if (cur && cur.hash === hash && cur.time >= time) return; // already known
      const entry: LedgerEntry = { path: change.path, time, origin: change.origin, hash, deleted: change.data === null };
      tx.set(lref, entry as unknown as Data);
      try {
        await tx.commit();
        return;
      } catch (err) {
        if (!(err instanceof FlyerbaseError) || !err.conflict || attempt >= 10) throw err;
        await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
      }
    }
  }
}
