// Transaction groups: the documents one Firestore transaction or batch
// changed, mirrored as one Flyerbase transaction, so a reader on Flyerbase
// sees all of them or none (docs/migrating-from-firebase.md, "5. Flip reads").
//
// The writer (the seam's Firestore adapter, or recordGroup in server code)
// adds a manifest document to the same commit: _mirror_txn/{id} with the
// paths written and deleted. The manifest commits with them, so its
// updateTime is their commit time. A trigger for any member finds the
// manifest, reads the other members from Firestore and applies the group.
// The member whose trigger arrives first applies everything; the others
// come out as duplicates.

import { FlyerbaseError, type Data, type Flyerbase } from "@flyerbase/web";
import { timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import { GroupTooLargeError, checkGroupSize, conflictCollection, maxGroupMembers, normTime, type Change, type Mirror, type Result } from "./mirror.js";

/** The Firestore collection of manifests. Give it a TTL policy on expireAt. */
export const groupCollection = "_mirror_txn";

/** How long a manifest is kept, by its expireAt field. */
export const groupTTLDays = 7;

/** A manifest as stored in Firestore. at is the writer's clock, close to the commit time. */
export interface GroupManifest {
  /** Every document the commit changed. */
  paths: string[];
  /** The ones it deleted. */
  deletes: string[];
  /** A server timestamp: within a few seconds of the commit time. */
  at: unknown;
  /** When Firestore's TTL policy may delete the manifest. */
  expireAt: unknown;
}

/** One manifest found for a change. */
export interface Group {
  id: string;
  paths: string[];
  deletes: string[];
}

/** A Firestore document as the group reader sees it. */
export interface GroupMember {
  path: string;
  exists: boolean;
  data?: Record<string, unknown>;
  /** Commit time of the document's current value. */
  updateTime?: TimestampLike | string;
}

/** Where groups are read from: Firestore (firestoreGroupSource), or a fake in tests. */
export interface GroupSource {
  /** The manifest for path committed at time (RFC 3339, nanoseconds), if any. */
  manifest(path: string, time: string): Promise<Group | undefined>;
  /** The current documents, read at one point in time. */
  getAll(paths: string[]): Promise<GroupMember[]>;
}

/** Manifests for a path committed this close to a change are looked at. */
const windowMs = 60_000;

const timeOf = (t: TimestampLike | string) => normTime(typeof t === "string" ? t : timestampString(t));

/** The structural parts of firebase-admin's Firestore that firestoreGroupSource needs. */
export interface GroupFirestoreLike {
  collection(path: string): {
    where(field: string, op: string, value: unknown): GroupQueryLike;
  };
  doc(path: string): unknown;
  getAll(...refs: unknown[]): Promise<{ ref: { path: string }; exists: boolean; data(): Record<string, unknown> | undefined; updateTime?: TimestampLike }[]>;
}

interface GroupQueryLike {
  where(field: string, op: string, value: unknown): GroupQueryLike;
  get(): Promise<{ docs: { id: string; data(): Record<string, unknown>; updateTime: TimestampLike }[] }>;
}

/**
 * firestoreGroupSource reads manifests and members with firebase-admin.
 * fromDate is Timestamp.fromDate from firebase-admin/firestore, passed in
 * so this module needs no Firebase import. The manifest query needs the
 * composite index on _mirror_txn (paths array-contains, at ascending)
 * from the README.
 */
export function firestoreGroupSource(fs: GroupFirestoreLike, fromDate: (d: Date) => unknown): GroupSource {
  return {
    async manifest(path, time) {
      const t = new Date(time).getTime();
      const res = await fs
        .collection(groupCollection)
        .where("paths", "array-contains", path)
        .where("at", ">=", fromDate(new Date(t - windowMs)))
        .where("at", "<=", fromDate(new Date(t + windowMs)))
        .get();
      const want = normTime(time);
      const d = res.docs.find((x) => timeOf(x.updateTime) === want);
      if (!d) return undefined;
      const m = d.data();
      return { id: d.id, paths: (m.paths as string[]) ?? [], deletes: (m.deletes as string[]) ?? [] };
    },
    async getAll(paths) {
      if (paths.length === 0) return [];
      const snaps = await fs.getAll(...paths.map((p) => fs.doc(p)));
      return snaps.map((s) => ({ path: s.ref.path, exists: s.exists, data: s.data(), updateTime: s.updateTime }));
    },
  };
}

export interface GroupOptions {
  /** Which other members to mirror with the change; default all. */
  include?: (path: string) => boolean;
}

/**
 * groupOf returns the changes to apply together with change: change alone
 * when no manifest names it, otherwise change and every other member of
 * its transaction. A member is taken from Firestore's current state only
 * while that is still the transaction's value: a document with that commit
 * time, or a deleted one that is still missing. A member changed again
 * since is left to its own trigger, since the transaction's value of it
 * has been replaced. Members carry change's origin: one transaction has
 * one author.
 */
export async function groupOf(source: GroupSource, change: Change, opts: GroupOptions = {}): Promise<{ group?: Group; changes: Change[] }> {
  const time = normTime(change.time);
  const g = await source.manifest(change.path, time);
  if (!g) return { changes: [change] };
  const deletes = new Set(g.deletes);
  const others = g.paths.filter((p) => p !== change.path && (opts.include?.(p) ?? true));
  // Before the members are read: a group this large never fits.
  checkGroupSize([change.path, ...others], g.id);
  return { group: g, changes: [change, ...(await currentMembers(source, others, deletes, change.time, change.origin))] };
}

/** The members in paths that still hold the value of the transaction committed at time. */
async function currentMembers(source: GroupSource, paths: string[], deletes: Set<string>, time: Change["time"], origin: string): Promise<Change[]> {
  const out: Change[] = [];
  const at = normTime(time);
  for (const m of await source.getAll(paths)) {
    if (deletes.has(m.path)) {
      if (!m.exists) out.push({ path: m.path, data: null, time, origin });
    } else if (m.exists && m.updateTime && timeOf(m.updateTime) === at) {
      out.push({ path: m.path, data: toFlyerbase(m.data ?? {}) as Data, time, origin });
    }
  }
  return out;
}

/** Why a group could not be mirrored. too_large: it needs more than one Flyerbase transaction may hold. */
export type GroupReason = "too_large";
export const groupReasons: GroupReason[] = ["too_large"];

/**
 * A group that could not be mirrored, stored at groupRecordPath(id) until
 * replayGroup has applied it. It holds what a replay needs, so it outlives
 * the manifest.
 */
export interface GroupRecord {
  /** The manifest's id. */
  group: string;
  reason: GroupReason;
  time: string;
  origin: string;
  paths: string[];
  deletes: string[];
  /** The members to mirror, after include, and how many fit in one transaction. */
  members: number;
  limit: number;
}

/** Where a group that could not be mirrored is recorded: one record for each group. */
export function groupRecordPath(id: string): string {
  return `${conflictCollection}/group-${id}`;
}

/** recordGroup stores the record; a second trigger of the same group finds it there. */
export async function recordGroup(db: Flyerbase, r: GroupRecord): Promise<void> {
  try {
    await db.doc(groupRecordPath(r.group)).create(r as unknown as Data);
  } catch (e) {
    if (!(e instanceof FlyerbaseError) || !e.conflict) throw e;
  }
}

/**
 * applyGroup mirrors change with the rest of its transaction. A group that is
 * too large for one Flyerbase transaction is recorded with recordGroup, and
 * nothing of it is written; the GroupTooLargeError that is thrown is
 * permanent, so do not deliver the change again.
 */
export async function applyGroup(source: GroupSource, mirror: Mirror, change: Change, opts: GroupOptions = {}): Promise<{ group?: Group; results: Result[] }> {
  const time = normTime(change.time);
  const found: { group?: Group } = {};
  const keep: GroupSource = {
    getAll: (paths) => source.getAll(paths),
    manifest: async (path, t) => (found.group = await source.manifest(path, t)),
  };
  try {
    const { group, changes } = await groupOf(keep, change, opts);
    return { group, results: await mirror.applyAll(changes) };
  } catch (e) {
    const g = found.group;
    if (e instanceof GroupTooLargeError && g) {
      await recordGroup(mirror.db, {
        group: g.id, reason: "too_large", time, origin: change.origin, paths: g.paths, deletes: g.deletes, members: e.paths.length, limit: e.limit,
      });
    }
    throw e;
  }
}

export interface ReplayOptions extends GroupOptions {
  /**
   * Give up on one transaction: apply the members in as many as it takes.
   * Readers on Flyerbase can then see some of the members without the
   * others, so do it while none read this slice there.
   */
  split?: boolean;
}

/**
 * replayGroup applies a recorded group from Firestore's current state and
 * removes the record. A member that was written again since has its own
 * trigger and is left out. A group that is still too large throws, and the
 * record stays: narrow it with include, or allow split.
 */
export async function replayGroup(source: GroupSource, mirror: Mirror, id: string, opts: ReplayOptions = {}): Promise<Result[]> {
  const ref = mirror.db.doc(groupRecordPath(id));
  const r = (await ref.get({ source: "server" })).data() as GroupRecord | undefined;
  if (!r) throw new Error(`no record of group ${id}`);
  const paths = r.paths.filter((p) => opts.include?.(p) ?? true);
  if (!opts.split) checkGroupSize(paths, id);
  const changes = await currentMembers(source, paths, new Set(r.deletes), r.time, r.origin);
  const results: Result[] = [];
  for (let i = 0; i < changes.length; i += maxGroupMembers) results.push(...(await mirror.applyAll(changes.slice(i, i + maxGroupMembers))));
  await ref.delete();
  return results;
}

/** A write in a transaction, for groupManifest. */
export interface GroupWrite {
  path: string;
  deleted?: boolean;
}

/**
 * groupManifest is the manifest for writes, ready to set in the same
 * Firestore transaction or batch. serverTimestamp is
 * FieldValue.serverTimestamp() and expireAt a Timestamp groupTTLDays from
 * now, from whichever Firestore SDK the writer uses. Returns undefined for
 * fewer than two documents: one document needs no group.
 *
 * It throws a GroupTooLargeError for more than maxGroupMembers documents, so
 * call it before the commit: Firestore would take the transaction, and the
 * bridge could never mirror it whole. Pass the triggers' include, if they
 * have one, to count only the documents that are mirrored.
 */
export function groupManifest(writes: GroupWrite[], serverTimestamp: unknown, expireAt: unknown, opts: GroupOptions = {}): GroupManifest | undefined {
  // The last write to a path decides whether the commit leaves it deleted.
  const last = new Map<string, boolean>();
  for (const w of writes) last.set(w.path, w.deleted === true);
  if (last.size < 2) return undefined;
  checkGroupSize([...last.keys()].filter((p) => opts.include?.(p) ?? true));
  return {
    paths: [...last.keys()],
    deletes: [...last].filter(([, d]) => d).map(([p]) => p),
    at: serverTimestamp,
    expireAt,
  };
}
