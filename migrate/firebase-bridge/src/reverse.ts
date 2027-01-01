// The reverse bridge: writes Flyerbase document changes back to Firestore
// for a slice whose writes have flipped, so old app builds keep seeing
// current data (docs/migrating-from-firebase.md, "6. Flip writes").
//
// It applies the same rule as the forward bridge: a change is applied only
// if it was committed later than the value the target holds. On the
// Firestore side the document and its ledger entry commit in one Firestore
// transaction. Structural types only, so this file needs no Firebase SDK.

import { createHash } from "node:crypto";
import { Bytes, DocumentReference, FlyerbaseError, GeoPoint, Timestamp, Transaction, decodeData, type Data, type Flyerbase } from "@flyerbase/web";
import { RefPath, timestampString, toFlyerbase, vectorValues, type TimestampLike } from "./firestore.js";
import { groupRecordPath, recordGroup, unnamedGroup, type GroupRecord } from "./groups.js";
import {
  GroupError,
  Mirror,
  conflictCollection,
  decide,
  hashData,
  held,
  ledgerPath,
  normTime,
  readCurrent,
  sourceDeletedOf,
  type Change,
  type ConflictRecord,
  type Held,
  type LedgerEntry,
  type Outcome,
} from "./mirror.js";
import type { OriginOptions } from "./origin-records.js";
import { pool } from "./pool.js";
import { flyerbaseCommits, maxReverseGroupMembers, pendingGroup, type CommitSource, type VersionedChange } from "./reverse-groups.js";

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
   * `(s, n) => new Timestamp(s, n)`, `(lat, lng) => new GeoPoint(lat, lng)` and
   * `(v) => FieldValue.vector(v)`.
   * Changes carry value types (ADR-0016), and these write them back as
   * Firestore types. Without them a timestamp is written as a Date (to the
   * millisecond) and a geopoint and a vector as a map, which Firestore refuses
   * for a vector.
   */
  values?: {
    timestamp(seconds: number, nanoseconds: number): unknown;
    geoPoint(latitude: number, longitude: number): unknown;
    vector?(values: number[]): unknown;
  };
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

/** A change, with the version of the Flyerbase document it is, if known. */
export interface MirroredChange extends Change {
  version?: number;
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
      if (x instanceof RefPath || x instanceof DocumentReference) return this.fs.doc(x.path); // the second in what was read with the SDK
      if (Array.isArray(x)) return x.map(out);
      const vector = vectorValues(x);
      if (vector && v?.vector) return v.vector(vector as number[]);
      if (x !== null && typeof x === "object") return Object.fromEntries(Object.entries(x).map(([k, y]) => [k, out(y)]));
      return x;
    };
    this.conv = opts.toFirestore ?? ((_, d) => out(d) as Record<string, unknown>);
    this.ignore = new Set(opts.ignoreOrigins ?? [bridgeWorkload]);
    this.conflicts = opts.conflicts;
  }

  /** Whether a change came from Firestore in the first place. */
  isEcho(origin: string): boolean {
    return this.ignore.has(origin);
  }

  get echoes(): Set<string> {
    return new Set(this.ignore);
  }

  /** The version of the Flyerbase document that Firestore has, if its ledger knows. */
  async mirroredVersion(path: string): Promise<number | undefined> {
    const led = await this.fs.runTransaction((tx) => tx.get(this.fs.doc(ledgerPath(path))));
    return led.exists ? (led.data() as unknown as LedgerEntry).version : undefined;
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
  async apply(change: MirroredChange, source?: (path: string) => Promise<LedgerEntry | undefined>): Promise<FsResult> {
    return (await this.applyAll([change], source))[0];
  }

  /**
   * applyAll decides each change as apply does and commits all of them, with
   * their ledger entries, in one Firestore transaction, so a reader there sees
   * all or none. If one is blocked, none is written and all are "blocked": those
   * that wait for a delete have the held time unknownTime.
   */
  async applyAll(changes: MirroredChange[], source?: (path: string) => Promise<LedgerEntry | undefined>): Promise<FsResult[]> {
    const live = changes
      .map((change, i) => ({ change, i, time: normTime(change.time), hash: hashData(change.data), ref: this.fs.doc(change.path), lref: this.fs.doc(ledgerPath(change.path)) }))
      .filter(({ change }) => !this.ignore.has(change.origin));
    const out = changes.map((): FsResult => ({ outcome: "echo", held: { hash: "" } }));
    if (live.length === 0) return out;
    await this.fs.runTransaction(async (tx) => {
      const evidence: (() => void)[] = [];
      const writes: (() => void)[] = [];
      let blocked = false;
      await Promise.all(live.map(async ({ change, i, time, hash, ref, lref }) => {
        const [doc, led] = await Promise.all([tx.get(ref), tx.get(lref)]);
        const src = doc.exists ? undefined : await source?.(change.path);
        const ledger = led.exists ? (led.data() as unknown as LedgerEntry) : undefined;
        let h = fsHeld(doc, ledger, src, led.updateTime);
        const heldData = doc.exists ? (toFlyerbase(doc.data() ?? {}) as Data) : undefined;
        if (change.version !== undefined && ledger?.version !== undefined && ledger.version > change.version) {
          out[i] = { outcome: "duplicate", held: h, heldData }; // a later one got here first
          return;
        }
        // A change from before Flyerbase's own delete is late, whenever
        // Firestore's delete was.
        if (h.time === unknownTime && src?.deleted && time < src.time) h = { time: src.time, hash: "" };
        if (h.time === unknownTime) {
          // Keep the evidence that Firestore had the document: the caller may
          // replace the Flyerbase entry it came from.
          if (!led.exists && src) {
            const { sourceDeleted: _, ...entry } = src;
            evidence.push(() => tx.set(lref, entry));
          }
          // A delete finds what it wants. It leaves the ledger alone, so that a
          // later change still waits for the time of Firestore's own delete.
          if (change.data !== null) blocked = true;
          out[i] = { outcome: change.data === null ? "duplicate" : "blocked", held: h, heldData };
          return;
        }
        const d = decide(h, time, hash);
        out[i] = { outcome: d === "apply" ? "applied" : d, held: h, heldData };
        if (d !== "apply") return;
        writes.push(() => {
          if (change.data !== null) tx.set(ref, this.conv(change.path, change.data));
          else if (doc.exists) tx.delete(ref);
          const entry: LedgerEntry = { path: change.path, time, origin: change.origin, hash, deleted: change.data === null };
          if (change.version !== undefined) entry.version = change.version;
          tx.set(lref, entry as unknown as Record<string, unknown>);
        });
      }));
      for (const w of blocked ? evidence : [...evidence, ...writes]) w();
      if (blocked) for (const { i } of live) out[i] = { ...out[i], outcome: "blocked" };
    });
    for (const { change, i, time, hash } of live) {
      if (out[i].outcome !== "conflict" || !this.conflicts) continue;
      const c: ConflictRecord = {
        path: change.path, time, origin: change.origin, hash,
        deleted: change.data === null, heldTime: out[i].held.time ?? "", heldHash: out[i].held.hash,
      };
      await this.conflicts.collection(conflictCollection).doc().create(c as unknown as Data);
    }
    return out;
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
  /** The batch or transaction it was written in, and how many events that has. */
  transactionid?: string;
  transactionsize?: number;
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
  /** Keep records of the values copied back to Flyerbase; see MirrorOptions.origins. */
  origins?: OriginOptions;
  /**
   * Keep every Flyerbase transaction whole for readers of Firestore. Each
   * event then takes along every document that belongs with its own; see
   * pendingGroup. Needs a Flyerbase that lists a document's commits.
   */
  atomicGroups?: boolean | { commits?: CommitSource; include?: (path: string) => boolean };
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
  private readonly groups?: { commits: CommitSource; include?: (path: string) => boolean };

  constructor(opts: ReverseBridgeOptions) {
    if (opts.atomicGroups) this.groups = { commits: flyerbaseCommits(opts.db), ...(opts.atomicGroups === true ? {} : opts.atomicGroups) };
    this.db = opts.db;
    this.firestore = opts.firestore;
    this.mirror = new Mirror({ db: opts.db, origins: opts.origins });
  }

  /**
   * handle returns once both sides agree on the change. It throws a
   * BlockedError for a change that must wait, and records it at blockedPath
   * in _mirror_conflicts until a later delivery settles it. With
   * atomicGroups it returns "blocked" for a group that no delivery can
   * settle: it is on record for replay.
   */
  async handle(e: DocumentEvent): Promise<Outcome> {
    const version = e.sequence === undefined ? undefined : Number(e.sequence);
    const change: MirroredChange = { ...changeFromDocumentEvent(e), version };
    let res: FsResult;
    let waiting: Change[] = [change];
    if (this.groups && !this.firestore.isEcho(change.origin)) {
      try {
        ({ res, waiting } = await this.applyGroup(change, e.transactionid));
      } catch (err) {
        if (!(err instanceof GroupError)) throw err;
        await recordGroup(this.db, {
          group: err.group!, reason: err.reason, strict: true, reverse: true, time: normTime(change.time), origin: change.origin,
          paths: err.paths, deletes: [], members: err.paths.length, limit: maxReverseGroupMembers,
        });
        // Not adopted: Flyerbase's ledger would say that Firestore had it.
        return "blocked";
      }
    } else {
      res = await this.firestore.apply(change, (path) => this.ledger(path));
    }
    if (res.outcome === "echo") {
      if (change.data === null) {
        // The forward bridge mirrored a delete made in Firestore.
        const deleted = sourceDeletedOf(await this.ledger(change.path));
        if (deleted !== undefined) await this.firestore.settleDelete(change.path, deleted);
      }
      return "echo";
    }
    const time = normTime(change.time);
    if (res.outcome === "blocked" && !waiting.some((c) => c.path === change.path)) {
      // Another document of the group holds it back, and Firestore never had
      // this one, which the ledger would say once it is adopted.
      return this.holdBack(waiting);
    }
    const deleted = await this.adopt(change, version);
    if (res.outcome === "blocked") {
      return this.holdBack(waiting);
    }
    // What Firestore holds is later: Flyerbase takes it over, or only its
    // commit time if the data is the same.
    let latest = time;
    if (res.outcome !== "applied" && res.held.time !== undefined && res.held.time !== unknownTime && res.held.time > time) {
      latest = res.held.time;
      await this.mirror.apply({ path: change.path, data: res.heldData ?? null, time: res.held.time, origin: repairOrigin, kind: "repair" });
    }
    if (deleted !== undefined && deleted > latest) {
      // The forward bridge delivered a later delete between the decision
      // above and the adoption, so the change lost on neither side.
      await this.mirror.apply({ path: change.path, data: null, time: deleted, origin: repairOrigin, kind: "repair" });
      await this.firestore.settleDelete(change.path, deleted);
    }
    const blocked = this.db.doc(blockedPath(change.path, time));
    try {
      if ((await readCurrent(this.db, blocked.path)).exists) await blocked.delete();
    } catch (err) {
      if (!(err instanceof FlyerbaseError) || err.status !== 404) throw err; // removed meanwhile
    }
    return res.outcome;
  }

  /**
   * applyGroup writes the event's document to Firestore together with every
   * document that belongs with it. waiting are the ones that hold it back.
   */
  private async applyGroup(change: MirroredChange, transactionid: string | undefined): Promise<{ res: FsResult; waiting: Change[] }> {
    const { path, version } = change;
    if (version === undefined) throw new Error(`${path}: atomic groups need the event's sequence`);
    const have = await this.firestore.mirroredVersion(path);
    const done: FsResult = { outcome: "duplicate", held: { hash: "" } };
    if (have !== undefined && have > version) return { res: done, waiting: [] };
    const id = `reverse-${transactionid || unnamedGroup(path, normTime(change.time))}`;
    const changes = have === version ? [] : await this.pending([path], id);
    const i = changes.findIndex((c) => c.path === path);
    // Firestore has it, or a later value of its own.
    if (i < 0) return { res: await this.firestore.apply(change, (p) => this.ledger(p)), waiting: [change] };
    const results = await this.firestore.applyAll(changes, (p) => this.ledger(p));
    const waiting = changes.filter((c, k) => results[k].outcome === "blocked" && results[k].held.time === unknownTime && c.data !== null);
    // A later write of this document has an event of its own.
    return { res: changes[i].version > version && waiting.length === 0 ? done : results[i], waiting };
  }

  private pending(paths: string[], id: string, unproven = false): Promise<VersionedChange[]> {
    return pendingGroup(paths, {
      db: this.db, id, unproven, commits: this.groups!.commits, include: this.groups!.include,
      mirrored: (p) => this.firestore.mirroredVersion(p), echoes: this.firestore.echoes,
    });
  }

  /**
   * replay applies a group that is on record because it was too large or could
   * not be proven whole, and removes the record. It takes the documents'
   * current state. With split it uses as many transactions as it takes and
   * accepts that the log lost some of the group, so readers of Firestore can
   * see part of it.
   */
  async replay(id: string, opts: { split?: boolean } = {}): Promise<FsResult[]> {
    if (!this.groups) throw new Error("replay needs atomicGroups");
    const ref = this.db.doc(groupRecordPath(id));
    const r = (await readCurrent(this.db, ref.path)).data() as GroupRecord | undefined;
    if (!r) throw new Error(`no record of group ${id}`);
    if (!r.reverse) throw new Error(`group ${id} is on its way to Flyerbase: use replayGroup`);
    const changes = await this.pending(r.paths, id, opts.split);
    const out: FsResult[] = [];
    for (let i = 0; i < changes.length; i += maxReverseGroupMembers) {
      const part = changes.slice(i, i + maxReverseGroupMembers);
      const res = await this.firestore.applyAll(part, (p) => this.ledger(p));
      const k = res.findIndex((x) => x.outcome === "blocked" && x.held.time === unknownTime);
      if (k >= 0) throw new BlockedError(part[k].path, normTime(part[k].time));
      out.push(...res);
      await pool(part, 8, async (c) => void (await this.adopt(c, c.version)));
    }
    await ref.delete();
    return out;
  }

  private async holdBack(waiting: Change[]): Promise<never> {
    for (const c of waiting) await this.recordBlocked(c);
    throw new BlockedError(waiting[0].path, normTime(waiting[0].time));
  }

  private async recordBlocked(change: Change): Promise<void> {
    const time = normTime(change.time);
    const c: ConflictRecord = { path: change.path, time, origin: change.origin, hash: hashData(change.data), deleted: false, heldTime: unknownTime, heldHash: "" };
    try {
      await this.db.doc(blockedPath(change.path, time)).create(c as unknown as Data);
    } catch (err) {
      if (!(err instanceof FlyerbaseError) || !err.conflict) throw err; // recorded by an earlier delivery
    }
  }

  /** The document's current entry in Flyerbase's ledger. */
  private async ledger(path: string): Promise<LedgerEntry | undefined> {
    return (await readCurrent(this.db, ledgerPath(path))).data() as LedgerEntry | undefined;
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
