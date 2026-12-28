// The reverse bridge: writes Flyerbase document changes back to Firestore
// for a slice whose writes have flipped, so old app builds keep seeing
// current data (docs/migrating-from-firebase.md, "6. Flip writes").
//
// It applies the same rule as the forward bridge: a change is applied only
// if it was committed later than the value the target holds. On the
// Firestore side the document and its ledger entry commit in one Firestore
// transaction. Structural types only, so this file needs no Firebase SDK.

import { createHash } from "node:crypto";
import { Bytes, FlyerbaseError, GeoPoint, Timestamp, Transaction, decodeData, type Data, type Flyerbase } from "@flyerbase/web";
import { RefPath, timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import {
  Mirror,
  conflictCollection,
  decide,
  hashData,
  held,
  ledgerPath,
  normTime,
  sourceDeletedOf,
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

/** The held time of a document that was deleted in Firestore at a time nobody has reported yet. */
export const unknownTime = "unknown";

/**
 * Whether the document is the value the reverse bridge wrote with its ledger
 * entry. The two commit together, so a document written after its entry was
 * written natively, even if its data is the same.
 */
function isMirrored(doc: FsSnapshot, hash: string, ledger: LedgerEntry | undefined, ledgerWritten?: TimestampLike): boolean {
  if (!ledger || ledger.deleted || ledger.hash !== hash) return false;
  return !doc.updateTime || !ledgerWritten || timestampString(doc.updateTime) <= timestampString(ledgerWritten);
}

/**
 * held on the Firestore side. A document that is still what the reverse
 * bridge wrote has the ledger's commit time. A document written natively, by
 * an old app build, has its own updateTime, which is a commit time on the
 * same scale.
 *
 * A native delete leaves no time in Firestore. Its commit time reaches
 * Flyerbase with the forward bridge, in the ledger entry there (source). Until
 * it does, the held time is unknownTime: a document that is missing although
 * either ledger says Firestore had it. A document that neither ledger knows
 * was never in Firestore, as far as anyone can tell.
 */
export function fsHeld(doc: FsSnapshot, ledger: LedgerEntry | undefined, source?: LedgerEntry, ledgerWritten?: TimestampLike): Held {
  if (doc.exists) {
    const hash = hashData(toFlyerbase(doc.data() ?? {}) as Data);
    if (isMirrored(doc, hash, ledger, ledgerWritten)) return { time: ledger!.time, hash };
    return doc.updateTime ? { time: timestampString(doc.updateTime), hash } : { hash };
  }
  // Flyerbase may have deleted it later still, which its ledger tells too.
  const orLater = (t: string) => ({ time: source?.deleted && source.time > t ? source.time : t, hash: "" });
  const deleted = sourceDeletedOf(source);
  if (deleted !== undefined && (!ledger || deleted > ledger.time)) return orLater(deleted);
  if (ledger?.deleted) return orLater(ledger.time);
  if (ledger || (source && !source.deleted)) return { time: unknownTime, hash: "" };
  return { hash: "" };
}

/** Where a change that is held back is recorded, until it is settled: one record for each change. */
export function blockedPath(path: string, time: string): string {
  return `${conflictCollection}/blocked-${createHash("sha256").update(`${path}\n${normTime(time)}`).digest("hex").slice(0, 32)}`;
}

/**
 * Thrown for a change that can't be ordered yet: its document was deleted in
 * Firestore, and the forward bridge has not mirrored that delete. Deliver the
 * event again later.
 */
export class BlockedError extends Error {
  constructor(
    readonly path: string,
    readonly time: string,
  ) {
    super(`${path}: deleted in Firestore at a time not known yet, so the change of ${time} waits for the forward bridge to mirror the delete`);
    this.name = "BlockedError";
  }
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
   *
   * source reads the document's entry in Flyerbase's ledger, which has the
   * time of a delete made in Firestore. It is asked only when the document
   * is missing. A change that can't be ordered against such a delete is
   * "blocked", and Firestore is left as it is.
   */
  async apply(change: Change, source?: () => Promise<LedgerEntry | undefined>): Promise<FsResult> {
    if (this.ignore.has(change.origin)) return { outcome: "echo", held: { hash: "" } };
    const time = normTime(change.time);
    const hash = hashData(change.data);
    const ref = this.fs.doc(change.path);
    const lref = this.fs.doc(ledgerPath(change.path));
    const res = await this.fs.runTransaction(async (tx): Promise<FsResult> => {
      const doc = await tx.get(ref);
      const led = await tx.get(lref);
      const src = doc.exists ? undefined : await source?.();
      let h = fsHeld(doc, led.exists ? (led.data() as unknown as LedgerEntry) : undefined, src, led.updateTime);
      const heldData = doc.exists ? (toFlyerbase(doc.data() ?? {}) as Data) : undefined;
      // A change from before Flyerbase's own delete is late, whenever
      // Firestore's delete was.
      if (h.time === unknownTime && src?.deleted && time < src.time) h = { time: src.time, hash: "" };
      if (h.time === unknownTime) {
        // Keep the evidence that Firestore had the document: the caller may
        // replace the Flyerbase entry it came from.
        if (!led.exists && src) {
          const { sourceDeleted: _, ...entry } = src;
          tx.set(lref, entry);
        }
        // A delete finds what it wants. It leaves the ledger alone, so that a
        // later change still waits for the time of Firestore's own delete.
        return { outcome: change.data === null ? "duplicate" : "blocked", held: h, heldData };
      }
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

  /**
   * settleDelete records that Firestore's document was deleted natively at
   * time. If an older change was mirrored after the delete, before anyone
   * knew of it, the document is deleted again.
   */
  async settleDelete(path: string, time: string): Promise<void> {
    const ref = this.fs.doc(path);
    const lref = this.fs.doc(ledgerPath(path));
    await this.fs.runTransaction(async (tx) => {
      const doc = await tx.get(ref);
      const led = await tx.get(lref);
      const ledger = led.exists ? (led.data() as unknown as LedgerEntry) : undefined;
      if (ledger && ledger.time >= time) return;
      if (doc.exists) {
        // Written natively since: that write has its own trigger.
        if (!isMirrored(doc, hashData(toFlyerbase(doc.data() ?? {}) as Data), ledger, led.updateTime)) return;
        tx.delete(ref);
      }
      const entry: LedgerEntry = { path, time, origin: repairOrigin, hash: "", deleted: true };
      tx.set(lref, entry as unknown as Record<string, unknown>);
    });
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

  /**
   * handle returns once both sides agree on the change. It throws a
   * BlockedError for a change that must wait, and records it at blockedPath
   * in _mirror_conflicts until a later delivery settles it.
   */
  async handle(e: DocumentEvent): Promise<Outcome> {
    const change = changeFromDocumentEvent(e);
    const res = await this.firestore.apply(change, () => this.ledger(change.path));
    if (res.outcome === "echo") {
      if (change.data === null) {
        // The forward bridge mirrored a delete made in Firestore.
        const deleted = sourceDeletedOf(await this.ledger(change.path));
        if (deleted !== undefined) await this.firestore.settleDelete(change.path, deleted);
      }
      return "echo";
    }
    const time = normTime(change.time);
    const version = e.sequence === undefined ? undefined : Number(e.sequence);
    const deleted = await this.adopt(change, version);
    const blocked = this.db.doc(blockedPath(change.path, time));
    if (res.outcome === "blocked") {
      const c: ConflictRecord = { path: change.path, time, origin: change.origin, hash: hashData(change.data), deleted: false, heldTime: unknownTime, heldHash: "" };
      try {
        await blocked.create(c as unknown as Data);
      } catch (err) {
        if (!(err instanceof FlyerbaseError) || !err.conflict) throw err; // recorded by an earlier delivery
      }
      throw new BlockedError(change.path, time);
    }
    // What Firestore holds is later: Flyerbase takes it over, or only its
    // commit time if the data is the same.
    let latest = time;
    if (res.outcome !== "applied" && res.held.time !== undefined && res.held.time !== unknownTime && res.held.time > time) {
      latest = res.held.time;
      await this.mirror.apply({ path: change.path, data: res.heldData ?? null, time: res.held.time, origin: repairOrigin });
    }
    if (deleted !== undefined && deleted > latest) {
      // The forward bridge delivered a later delete between the decision
      // above and the adoption, so the change lost on neither side.
      await this.mirror.apply({ path: change.path, data: null, time: deleted, origin: repairOrigin });
      await this.firestore.settleDelete(change.path, deleted);
    }
    try {
      if ((await blocked.get({ source: "server" })).exists) await blocked.delete();
    } catch (err) {
      if (!(err instanceof FlyerbaseError) || err.status !== 404) throw err; // removed meanwhile
    }
    return res.outcome;
  }

  /** The document's current entry in Flyerbase's ledger, checked against the log. */
  private async ledger(path: string): Promise<LedgerEntry | undefined> {
    let minVersion: number | undefined;
    for (let attempt = 1; ; attempt++) {
      const tx = new Transaction(this.db);
      const l = await tx.get(this.db.doc(ledgerPath(path)), { minVersion });
      try {
        await tx.check();
        return l.data() as LedgerEntry | undefined;
      } catch (err) {
        if (!(err instanceof FlyerbaseError) || !err.conflict || attempt >= 10) throw err;
        minVersion = err.conflictAt?.version;
        await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
      }
    }
  }

  /**
   * adopt records a native Flyerbase write in the Flyerbase ledger, if the
   * document is still at the event's version. A later change has its own
   * event, so a moved document is left alone. It returns the time of the
   * latest delete in Firestore that the ledger knows of.
   */
  private async adopt(change: Change, version: number | undefined): Promise<string | undefined> {
    const time = normTime(change.time);
    const hash = hashData(change.data);
    const ref = this.db.doc(change.path);
    const lref = this.db.doc(ledgerPath(change.path));
    for (let attempt = 1; ; attempt++) {
      const tx = new Transaction(this.db);
      const led = await tx.get(lref);
      const doc = await tx.get(ref, { minVersion: version ?? led.version });
      const cur = led.data() as LedgerEntry | undefined;
      const deleted = sourceDeletedOf(cur);
      const moved = change.data === null ? doc.exists : !doc.exists || (version !== undefined && doc.version !== version);
      const known = cur !== undefined && cur.hash === hash && cur.deleted === (change.data === null) && cur.time >= time && doc.version <= led.version;
      try {
        const h = held(doc, cur, led.version);
        if (change.data === null && doc.exists && h.time !== undefined && h.time !== "native" && h.time < time) {
          // The forward bridge mirrored an older change after this delete: a
          // missing document has no version to show that it was deleted
          // later. Delete it again.
          tx.delete(ref);
        } else if (moved || known) {
          await tx.check();
          return deleted;
        }
        const entry: LedgerEntry = { path: change.path, time, origin: change.origin, hash, deleted: change.data === null };
        // "" says that a tombstone is of a delete on Flyerbase, not in Firestore.
        if (deleted !== undefined || change.data === null) entry.sourceDeleted = deleted ?? "";
        tx.set(lref, entry as unknown as Data);
        await tx.commit();
        return deleted;
      } catch (err) {
        if (!(err instanceof FlyerbaseError) || !err.conflict || attempt >= 10) throw err;
        await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
      }
    }
  }
}
