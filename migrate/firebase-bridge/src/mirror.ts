// The mirror rule of the strangler fig migration (docs/migrating-from-firebase.md,
// "3. Mirror"): a mirrored change is applied only if it was committed later
// than the value the target holds. The original commit times travel in a
// ledger entry per document, written in the same transaction as the document.

import { createHash } from "node:crypto";
import { Bytes, DocumentReference, FlyerbaseError, GeoPoint, Timestamp, Transaction, transactionLimits, type Data, type DocumentSnapshot, type Flyerbase } from "@flyerbase/web";
import { RefPath } from "./firestore.js";
import { pool } from "./pool.js";
import { eventCollection, originCollection, sourceKey, type OriginOptions, type OriginRecord, type SourceEvent } from "./origin-records.js";

/** One change read from the source side, such as a Firestore trigger. */
export interface Change {
  /** Document path, e.g. posts/p1. */
  path: string;
  /** The document after the change; null for a delete. */
  data: Data | null;
  /** The source's commit time: an RFC 3339 string (nanoseconds kept) or a Date. */
  time: string | Date;
  /** Who made the change on the source side, e.g. "user:abc" or "sa:reverse-bridge@...". */
  origin: string;
  /** How the change got here; default "live". */
  kind?: ChangeKind;
  /** The id of the trigger's event that brought this very change. */
  eventId?: string;
  /** With eventId: the document before the write, and that value's commit time; null if there was none. */
  before?: { data: Data; time: string } | null;
  /** The transaction group it was committed in, if known. */
  commit?: string;
  /** The time is not that of a write: the document was found gone. */
  inferred?: boolean;
}

/** See SourceContext.kind. */
export type ChangeKind = "live" | "backfill" | "repair" | "replay";

/** What apply did with a change. */
export type Outcome =
  /** Written to the target. */
  | "applied"
  /** The target already holds this value or a later one with the same data. */
  | "duplicate"
  /** The target holds a later value with different data; recorded as a conflict. */
  | "conflict"
  /** Made by the other bridge direction: dropped, never mirrored back. */
  | "echo"
  /**
   * Not written, and on record in conflictCollection. From the reverse
   * bridge: the document was deleted in Firestore at a time not known yet,
   * so nothing says whether the change is older; deliver it again once the
   * forward bridge has mirrored the delete. From a trigger of the forward
   * bridge: the change's group is too large; see replayGroup.
   */
  | "blocked";

/** What Mirror does with a change: it never holds one back. */
export type MirrorOutcome = Exclude<Outcome, "blocked">;

/** The outcome of apply and the log version it is based on. */
export interface Result {
  outcome: MirrorOutcome;
  /**
   * The document's version after the write, or the highest version the
   * decision read; pass it as minVersion to read what the decision saw.
   * 0 for an echo.
   */
  version: number;
}

/** The ledger entry for one document, stored at ledgerPath(path). */
export interface LedgerEntry {
  path: string;
  /** Commit time on the source side, normalized by normTime. */
  time: string;
  origin: string;
  /** hashData of the data written, or "" for a delete. */
  hash: string;
  deleted: boolean;
  /**
   * Flyerbase's ledger only: the commit time of the latest delete seen in
   * Firestore, whether it won or lost. A deleted Firestore document has no
   * time of its own, so the reverse bridge orders late changes against this
   * one. "" on a tombstone of a delete made on Flyerbase.
   */
  sourceDeleted?: string;
  /**
   * Firestore's ledger only: the version of the Flyerbase document that
   * Firestore has. The reverse bridge finds the commits after it.
   */
  version?: number;
}

/** The latest delete in Firestore that a Flyerbase ledger entry knows of. */
export function sourceDeletedOf(l: LedgerEntry | undefined): string | undefined {
  // Tombstones written before the field existed came from Firestore.
  if (l?.sourceDeleted === undefined) return l?.deleted ? l.time : undefined;
  return l.sourceDeleted || undefined;
}

/** A losing change, stored in conflictCollection for someone to look at. */
export interface ConflictRecord {
  path: string;
  time: string;
  origin: string;
  hash: string;
  deleted: boolean;
  /**
   * The commit time the target held, "native" for a write the ledger never
   * saw, or "unknown" for a change the reverse bridge holds back (blocked).
   */
  heldTime: string;
  heldHash: string;
}

export const ledgerCollection = "_mirror";
export const conflictCollection = "_mirror_conflicts";

/** The ledger document's path for a document path: _mirror/{hash}. */
export function ledgerPath(path: string): string {
  return `${ledgerCollection}/${createHash("sha256").update(path).digest("hex").slice(0, 32)}`;
}

/**
 * JSON with sorted keys, so equal data hashes equal whatever the key order.
 * Value types are tagged, so a Timestamp and its string differ, and a
 * reference hashes the same whether it came from Firestore or Flyerbase.
 */
export function canonicalJSON(v: unknown): string {
  if (v instanceof Timestamp) return canonicalJSON({ $timestamp: v.valueOf() });
  if (v instanceof Bytes) return canonicalJSON({ $bytes: v.toBase64() });
  if (v instanceof GeoPoint) return canonicalJSON({ $geopoint: [v.latitude, v.longitude] });
  if (v instanceof RefPath || v instanceof DocumentReference) return canonicalJSON({ $reference: v.path });
  if (Array.isArray(v)) return `[${v.map(canonicalJSON).join(",")}]`;
  if (v !== null && typeof v === "object" && !(v instanceof Date)) {
    const o = v as Record<string, unknown>;
    return `{${Object.keys(o)
      .filter((k) => o[k] !== undefined)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${canonicalJSON(o[k])}`)
      .join(",")}}`;
  }
  return JSON.stringify(v);
}

/** v with each RefPath made a DocumentReference of db, which the web SDK writes as a reference. */
export function withRefs(v: unknown, db: Flyerbase): unknown {
  if (v instanceof RefPath) return db.doc(v.path);
  if (Array.isArray(v)) return v.map((x) => withRefs(x, db));
  if (v !== null && typeof v === "object" && Object.getPrototypeOf(v) === Object.prototype) {
    return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, withRefs(x, db)]));
  }
  return v;
}

/** A content hash of a document's data; "" for no document. */
export function hashData(d: Data | null | undefined): string {
  return d == null ? "" : createHash("sha256").update(canonicalJSON(d)).digest("hex");
}

const rfc3339 = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/;

/**
 * A commit time as UTC with nine fraction digits, so times compare as
 * strings without losing Firestore's microseconds.
 */
export function normTime(t: string | Date): string {
  if (t instanceof Date) {
    if (Number.isNaN(t.getTime())) throw new Error("invalid commit time");
    return t.toISOString().replace(/\.(\d{3})Z$/, ".$1000000Z");
  }
  const m = rfc3339.exec(t);
  if (!m) throw new Error(`commit time ${JSON.stringify(t)} is not RFC 3339`);
  const frac = (m[2] ?? "").padEnd(9, "0");
  if (m[3] === "Z") return `${m[1]}.${frac}Z`;
  const whole = new Date(`${m[1]}${m[3]}`); // shift to UTC, then put the fraction back
  return `${whole.toISOString().slice(0, 19)}.${frac}Z`;
}

/** Reads a document as the log has it: a plain read may lag behind. */
export async function readCurrent(db: Flyerbase, path: string): Promise<DocumentSnapshot> {
  let minVersion: number | undefined;
  for (let attempt = 1; ; attempt++) {
    const tx = new Transaction(db);
    const snap = await tx.get(db.doc(path), { minVersion });
    try {
      await tx.check();
      return snap;
    } catch (err) {
      if (!(err instanceof FlyerbaseError) || !err.conflict || attempt >= 10) throw err;
      minVersion = err.conflictAt?.version;
      await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
    }
  }
}

/** What the target holds for a path, as the rule sees it. */
export interface Held {
  /** Commit time of the held value; "native" when a write bypassed the ledger. */
  time?: string;
  hash: string;
}

/**
 * held works out the commit time of the value the target holds. The
 * ledger's time counts only while the document is still what the bridge
 * wrote: a document that changed without the ledger (a write made on the
 * target directly) is newer than anything mirrored, so it wins. The entry
 * is written after the document, so a document with a later version than its
 * entry was written directly, even if its data is the same again.
 */
export function held(doc: DocumentSnapshot, ledger: LedgerEntry | undefined, ledgerVersion = Infinity): Held {
  const hash = doc.exists ? hashData(doc.data()) : "";
  if (ledger && ledger.hash === hash && ledger.deleted === !doc.exists && doc.version <= ledgerVersion) return { time: ledger.time, hash };
  if (!doc.exists && !ledger) return { hash };
  return { time: "native", hash };
}

/** decide applies the rule: newer wins, an older or equal change loses. */
export function decide(h: Held, time: string, hash: string): "apply" | "duplicate" | "conflict" {
  if (h.time === undefined || (h.time !== "native" && time > h.time)) return "apply";
  return hash === h.hash ? "duplicate" : "conflict";
}

/** What the bridge spends on each document it mirrors: the document and its ledger entry, both read and written. */
const perMember = { reads: 2, writes: 2 } as const;
/** What it spends besides: the records of where the changes came from; see MirrorOptions.origins. */
const perGroup = { reads: 1, writes: 2 } as const;

/**
 * The most documents that are sure to be mirrored in one Flyerbase
 * transaction: 249. A delete of a document Flyerbase doesn't have, or a
 * document that is there already, writes less, but every member is read with
 * its ledger entry, so no larger group ever fits.
 */
export const maxGroupMembers = Math.min(Math.floor((transactionLimits.reads - perGroup.reads) / perMember.reads), Math.floor((transactionLimits.writes - perGroup.writes) / perMember.writes));

/** Why a group can't be mirrored; see GroupRecord. */
export type GroupReason = "too_large" | "unproven";

/** A group that can't be mirrored as one, however often its triggers are delivered. */
export class GroupError extends Error {
  constructor(
    readonly reason: GroupReason,
    /** The documents to mirror. */
    readonly paths: string[],
    readonly group: string | undefined,
    message: string,
  ) {
    super(message);
    this.name = "GroupError";
  }
}

/** A group with more members than one Flyerbase transaction can mirror. */
export class GroupTooLargeError extends GroupError {
  readonly limit = maxGroupMembers;
  /** What mirroring the group would take, and what a transaction may hold. */
  readonly required: { reads: number; writes: number };
  readonly available = transactionLimits;
  constructor(paths: string[], group?: string) {
    super(
      "too_large",
      paths,
      group,
      `${group ? `group ${group}` : "a transaction"} changes ${paths.length} mirrored documents, and at most ${maxGroupMembers} fit in one Flyerbase transaction ` +
        `(${perMember.reads} reads and ${perMember.writes} writes for each, of ${transactionLimits.reads} and ${transactionLimits.writes}): ` +
        `commit fewer documents at once, or leave out those that are not mirrored with include`,
    );
    this.name = "GroupTooLargeError";
    this.required = { reads: paths.length * perMember.reads + perGroup.reads, writes: paths.length * perMember.writes + perGroup.writes };
  }
}

/** Throws a GroupTooLargeError if the documents at paths can't be mirrored in one transaction. */
export function checkGroupSize(paths: string[], group?: string): void {
  if (paths.length > maxGroupMembers) throw new GroupTooLargeError(paths, group);
}

export interface MirrorOptions {
  /** The client to write with, signed in as the bridge workload. */
  db: Flyerbase;
  /**
   * Origins to drop: the other direction's bridge account, so a change it
   * mirrored is not sent back.
   */
  ignoreOrigins?: string[];
  /**
   * Keep a record of where each mirrored write came from, for sourceOfEvent.
   * With feed it also keeps every Firestore write with its values; see
   * transitions. The bridge's policy must cover _mirror_origins and
   * _mirror_events.
   */
  origins?: OriginOptions;
  /** Called for each outcome, for logs and metrics. */
  onOutcome?: (change: Change, outcome: Outcome) => void;
}

/** A record keeps the value before a write only below this size, as JSON: the values share one message on the log. */
const maxBeforeBytes = 256 * 1024;

/** Mirror applies changes to one target under the rule. */
export class Mirror {
  /** The client the mirror writes with. */
  readonly db: Flyerbase;
  private readonly ignore: Set<string>;
  private readonly onOutcome?: (change: Change, outcome: Outcome) => void;
  private readonly origins?: OriginOptions;

  constructor(opts: MirrorOptions) {
    this.db = opts.db;
    this.ignore = new Set(opts.ignoreOrigins ?? []);
    this.onOutcome = opts.onOutcome;
    this.origins = opts.origins;
  }

  /**
   * apply writes the change and its ledger entry in one transaction if it
   * is newer than what the target holds. A lost race (another delivery
   * committed in between) reruns the transaction, which then sees the
   * winner. A losing change with different data is stored in
   * _mirror_conflicts in the same transaction. Every decision is checked
   * against the log before it counts, so none rests on a read that a
   * lagging projection served.
   */
  async apply(change: Change): Promise<Result> {
    const [out] = await this.applyAll([change]);
    return out;
  }

  /**
   * applyAll decides each change under the rule, as apply does, and commits
   * all of them in one Flyerbase transaction: the changes one Firestore
   * transaction made, so a reader sees all of them or none. Each change
   * still wins or loses on its own. Results are in the order of changes.
   * Paths must differ. More than maxGroupMembers changes throw a
   * GroupTooLargeError, and nothing is written.
   */
  async applyAll(changes: Change[]): Promise<Result[]> {
    const paths = new Set(changes.map((c) => c.path));
    if (paths.size !== changes.length) throw new Error("applyAll: a path appears twice");
    const out = await this.run(changes);
    changes.forEach((c, i) => this.onOutcome?.(c, out[i].outcome));
    return out;
  }

  private sourceEvent(source: string, c: Change): SourceEvent {
    const time = normTime(c.time);
    const out: SourceEvent = {
      source, path: c.path, time, eventId: c.eventId!, origin: c.origin, hash: hashData(c.data), deleted: c.data === null,
      at: normTime(new Date()), ...(c.commit === undefined ? {} : { commit: c.commit }), ...(this.ignore.has(c.origin) ? { echo: true } : {}),
    };
    const feed = this.origins?.feed;
    if (!feed || time < normTime(feed.since)) return out;
    out.type = c.data === null ? "deleted" : c.before ? "updated" : "created";
    if (c.data !== null) out.after = withRefs(c.data, this.db) as Data;
    if (c.before) {
      out.beforeTime = normTime(c.before.time);
      out.beforeKey = sourceKey(source, c.path, out.beforeTime);
      if (canonicalJSON(c.before.data).length + canonicalJSON(c.data).length <= maxBeforeBytes) out.before = withRefs(c.before.data, this.db) as Data;
    }
    return out;
  }

  /** Whether each trigger has something of its own to record; see recordEvent. */
  get recordsOrigins(): boolean {
    return this.origins !== undefined;
  }

  /**
   * recordEvent keeps what a trigger told of a change that is not applied
   * itself. applyAll does it for those it is given.
   */
  async recordEvent(change: Change): Promise<void> {
    if (!this.origins || change.eventId === undefined) return;
    const { source } = this.origins;
    const ref = this.db.doc(`${eventCollection}/${sourceKey(source, change.path, normTime(change.time))}`);
    try {
      await ref.create(this.sourceEvent(source, change) as unknown as Data);
    } catch (e) {
      if (!(e instanceof FlyerbaseError) || !e.conflict) throw e; // delivered before
    }
  }

  private async run(changes: Change[]): Promise<Result[]> {
    const results: (Result | undefined)[] = changes.map((c) => (this.ignore.has(c.origin) ? { outcome: "echo", version: 0 } : undefined));
    const live = changes
      .map((change, i) => ({ change, i, time: normTime(change.time), hash: hashData(change.data) }))
      .filter(({ i }) => results[i] === undefined);
    // The feed has the reverse bridge's writes too, or the ones around them would seem to be missing.
    if (this.origins?.feed) for (const c of changes) if (this.ignore.has(c.origin)) await this.recordEvent(c);
    if (live.length === 0) return results as Result[];
    checkGroupSize(live.map((l) => l.change.path));
    for (let attempt = 1; ; attempt++) {
      const tx = new Transaction(this.db);
      let writes = false;
      const decided: { i: number; d: "apply" | "duplicate" | "conflict"; read: number }[] = [];
      // Reads come from a projection that may lag the log, and two reads
      // are not one snapshot. The ledger is written with every mirrored
      // write, so: read it, read the document at least as new, then check
      // the ledger did not move. The pair is then consistent. A transaction
      // reads everything before its first write.
      let moved = false;
      const pairs: { doc: DocumentSnapshot; lsnap: DocumentSnapshot }[] = [];
      const events: { ref: DocumentReference; record: SourceEvent }[] = [];
      const decisions = (k: number) => {
        const { doc, lsnap } = pairs[k];
        const h = held(doc, lsnap.data() as LedgerEntry | undefined, lsnap.version);
        return { h, d: decide(h, live[k].time, live[k].hash) };
      };
      // Several at once: the longer the reads take, the more often somebody
      // else's commit comes between.
      await pool([...live.keys()], 8, async (k) => {
        if (moved) return;
        const { path } = live[k].change;
        const lref = this.db.doc(ledgerPath(path));
        const lsnap = await tx.get(lref);
        const doc = await tx.get(this.db.doc(path), { minVersion: lsnap.version });
        const again = await lref.get({ minVersion: doc.version, source: "server" });
        if (again.version !== lsnap.version) moved = true;
        pairs[k] = { doc, lsnap };
      });
      if (!moved && this.origins) {
        const { source } = this.origins;
        // Whatever becomes of the change, its trigger has told who made it.
        for (const { change, time, hash } of live) {
          if (change.eventId === undefined) continue;
          const ref = this.db.doc(`${eventCollection}/${sourceKey(source, change.path, time)}`);
          if (!(await tx.get(ref)).exists) events.push({ ref, record: this.sourceEvent(source, change) });
        }
      }
      if (!moved) {
        // First, so that whoever sees the writes sees it too.
        const applied = live.filter((_, k) => decisions(k).d === "apply");
        if (this.origins && applied.length > 0) {
          const { source } = this.origins;
          const record: OriginRecord = {
            seq: Math.max(...pairs.flatMap((p) => [p.doc.version, p.lsnap.version])), at: normTime(new Date()), paths: applied.map((l) => l.change.path),
            members: applied.map(({ change: { path, origin, kind, commit, inferred }, time, hash }) => ({
              path, source, key: sourceKey(source, path, time), time, kind: kind ?? "live", hash, origin,
              ...(commit === undefined ? {} : { commit }), ...(inferred ? { inferred } : {}),
            })),
          };
          tx.create(this.db.collection(originCollection).doc(), record as unknown as Data);
        }
        for (const { ref, record } of events) {
          tx.create(ref, record as unknown as Data);
          writes = true;
        }
        live.forEach(({ change, i, time, hash }, k) => {
          const { doc, lsnap } = pairs[k];
          const ledger = lsnap.data() as LedgerEntry | undefined;
          const { h, d } = decisions(k);
          decided.push({ i, d, read: Math.max(doc.version, lsnap.version) });
          // A losing decision must rest on the latest state too, not only a
          // consistent one: the pair may predate a write that changes the
          // outcome, such as an adoption that replaces "native" with a
          // commit time. So duplicates check their reads against the log,
          // and a conflict commits its record together with its reads.
          if (d === "conflict") {
            const c: ConflictRecord = {
              path: change.path, time, origin: change.origin, hash,
              deleted: change.data === null, heldTime: h.time ?? "", heldHash: h.hash,
            };
            tx.create(this.db.collection(conflictCollection).doc(), c as unknown as Data);
            writes = true;
          }
          const known = sourceDeletedOf(ledger);
          const sourceDeleted = change.data === null && (known === undefined || time > known) ? time : known;
          if (d !== "apply" && sourceDeleted !== known) {
            // A delete that lost still tells the reverse bridge when the
            // Firestore document went away. Next to a document written
            // directly the entry must not match it, now that it is newer.
            const entry: LedgerEntry = ledger && h.time !== "native" ? ledger : { path: change.path, time: "", origin: "", hash: "", deleted: false };
            tx.set(this.db.doc(ledgerPath(change.path)), { ...entry, sourceDeleted } as unknown as Data);
            writes = true;
          }
          if (d === "apply") {
            const ref = this.db.doc(change.path);
            if (change.data === null) {
              if (doc.exists) tx.delete(ref);
            } else {
              tx.set(ref, withRefs(change.data, this.db) as Data);
            }
            const entry: LedgerEntry = { path: change.path, time, origin: change.origin, hash, deleted: change.data === null };
            if (sourceDeleted !== undefined) entry.sourceDeleted = sourceDeleted;
            tx.set(this.db.doc(ledgerPath(change.path)), entry as unknown as Data);
            writes = true;
          }
        });
      }
      if (moved) {
        if (attempt >= 50) throw new Error(`mirror ${live.map((l) => l.change.path).join(", ")}: the ledger keeps moving`);
        continue;
      }
      try {
        // A decision that writes nothing (all duplicates) only checks its reads.
        const versions = new Map<string, number>();
        if (!writes) {
          await tx.check();
        } else {
          const res = await tx.commit();
          for (const w of res.writes) versions.set(w.path, w.version);
        }
        for (const { i, d, read } of decided) {
          const v = d === "apply" ? Math.max(versions.get(ledgerPath(changes[i].path)) ?? 0, versions.get(changes[i].path) ?? 0) : read;
          results[i] = { outcome: d === "apply" ? "applied" : d, version: v };
        }
        return results as Result[];
      } catch (e) {
        // Lost a race, or read a projection that lagged the log: read again.
        if (!(e instanceof FlyerbaseError) || !e.conflict || attempt >= 10) throw e;
        await new Promise((r) => setTimeout(r, Math.min(25 * 2 ** attempt, 1000) * Math.random()));
      }
    }
  }
}
