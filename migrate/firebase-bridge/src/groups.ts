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

import { timestampString, toFlyerbase, type TimestampLike } from "./firestore.js";
import { normTime, type Change } from "./mirror.js";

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
  const out: Change[] = [change];
  for (const m of await source.getAll(others)) {
    if (deletes.has(m.path)) {
      if (!m.exists) out.push({ path: m.path, data: null, time: change.time, origin: change.origin });
    } else if (m.exists && m.updateTime && timeOf(m.updateTime) === time) {
      out.push({ path: m.path, data: toFlyerbase(m.data ?? {}) as Change["data"] & object, time: change.time, origin: change.origin });
    }
  }
  return { group: g, changes: out };
}

/** A write in a transaction, for recordGroup. */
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
 */
export function groupManifest(writes: GroupWrite[], serverTimestamp: unknown, expireAt: unknown): GroupManifest | undefined {
  // The last write to a path decides whether the commit leaves it deleted.
  const last = new Map<string, boolean>();
  for (const w of writes) last.set(w.path, w.deleted === true);
  if (last.size < 2) return undefined;
  return {
    paths: [...last.keys()],
    deletes: [...last].filter(([, d]) => d).map(([p]) => p),
    at: serverTimestamp,
    expireAt,
  };
}
