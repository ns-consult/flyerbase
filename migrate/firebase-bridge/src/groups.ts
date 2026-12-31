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
import { pool } from "./pool.js";
import { GroupError, checkGroupSize, conflictCollection, held, ledgerPath, maxGroupMembers, normTime, readCurrent, sourceDeletedOf, type Change, type GroupReason, type LedgerEntry, type Mirror, type Result } from "./mirror.js";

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

/** A manifest with its commit time. */
export interface CommittedGroup extends Group {
  time: string;
}

/** Where groups are read from: Firestore (firestoreGroupSource), or a fake in tests. */
export interface GroupSource {
  /**
   * The manifests that name path, committed at after or later; without after,
   * all there are. Without path, those of any document.
   */
  manifests(path: string | undefined, after: string | undefined): Promise<CommittedGroup[]>;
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
  collection(path: string): GroupQueryLike;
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
  const group = (d: { id: string; data(): Record<string, unknown> }): Group => {
    const m = d.data();
    return { id: d.id, paths: (m.paths as string[]) ?? [], deletes: (m.deletes as string[]) ?? [] };
  };
  return {
    async manifests(path, after) {
      let q: GroupQueryLike = fs.collection(groupCollection);
      if (path !== undefined) q = q.where("paths", "array-contains", path);
      if (after !== undefined) q = q.where("at", ">=", fromDate(new Date(new Date(after).getTime() - windowMs)));
      const from = after === undefined ? "" : normTime(after);
      return (await q.get()).docs.map((d) => ({ ...group(d), time: timeOf(d.updateTime) })).filter((g) => g.time >= from);
    },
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
      return d && group(d);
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
  /**
   * Keep every transaction whole for readers on Flyerbase, also when a member
   * has changed again or triggers arrive out of order; see strictGroupOf. It
   * costs a manifest query and a ledger read for each document.
   */
  strict?: boolean;
}

/**
 * strictGroupOf returns the changes to apply together with change so that a
 * reader never sees a combination the source did not commit. Without it, two
 * things can show one: a member that was written again is left out of its
 * group, and its newer value can arrive before the group.
 *
 * It takes every group that names the document and is not mirrored yet, the
 * groups that name those groups' members, and so on, and gives all of their
 * documents as Firestore has them now. Flyerbase then goes from one state the
 * source committed to a later one. Values in between are not published.
 *
 * A document that is gone, and that no group says was deleted, gets a time
 * just after the last one known. Its own trigger brings the real time.
 */
export async function strictGroupOf(source: GroupSource, db: Flyerbase, change: Change, opts: GroupOptions & { now?: () => number } = {}): Promise<{ group?: Group; changes: Change[] }> {
  const time = normTime(change.time);
  const own = await source.manifest(change.path, time);
  if ((opts.now ?? Date.now)() - Date.parse(time) > provenMs) {
    throw new GroupError(
      "unproven", [change.path], own?.id ?? unnamedGroup(change.path, time),
      `the change of ${change.path} at ${time} is older than manifests are sure to be kept: other documents of its transactions may not be known any more`,
    );
  }
  const { groups, changes } = await closure(source, db, [change.path], own ? [{ ...own, time }] : [], [change], opts);
  // On its own, the change is a state the source committed.
  if (groups.length === 0) return { changes: [change] };
  checkGroupSize(changes.map((c) => c.path), own?.id ?? unnamedGroup(change.path, time));
  const i = changes.findIndex((c) => c.path === change.path);
  const mine = changes.splice(i, 1)[0];
  const known = (c: Change) => (normTime(c.time) === time ? { ...c, origin: change.origin } : c);
  // The event brought the image that is still there. It brings only its own
  // record when the document has changed since; see applyGroup.
  const first = normTime(mine.time) === time ? { ...known(mine), eventId: change.eventId, before: change.before } : mine;
  return { group: own, changes: [first, ...changes.map(known)] };
}

/** Manifests are kept for groupTTLDays; a day is left for the triggers and the clocks. */
const provenMs = (groupTTLDays - 1) * 24 * 3600 * 1000;

/** The id for the record of a change that no manifest or transaction names. */
export function unnamedGroup(path: string, time: string): string {
  return `change-${ledgerPath(`${path}@${time}`).split("/")[1]}`;
}

/** The latest source time that Flyerbase's ledger has for a document. */
function mirroredTime(l: LedgerEntry | undefined): string | undefined {
  const deleted = sourceDeletedOf(l);
  const t = l?.time || undefined;
  return deleted !== undefined && (t === undefined || deleted > t) ? deleted : t;
}

/**
 * closure collects the documents that must be published together with paths:
 * those of every group in known, and of every group that names one of them and
 * is later than what Flyerbase has of it. It returns the current state of
 * those that Flyerbase doesn't have yet, and of the seen ones.
 * seen are changes known from elsewhere, for the time of a delete. A ledger
 * that read returns late only makes the group larger than it has to be.
 */
async function closure(source: GroupSource, db: Flyerbase, paths: string[], known: CommittedGroup[], seen: Pick<Change, "path" | "data" | "time">[], opts: GroupOptions, read = (path: string) => db.doc(path).get({ source: "server" })): Promise<{ groups: CommittedGroup[]; changes: Change[] }> {
  const include = (p: string) => opts.include?.(p) ?? true;
  const groups = new Map(known.map((g) => [g.id, g]));
  const all = new Set([...paths, ...known.flatMap((g) => g.paths.filter(include))]);
  const since = new Map<string, string | undefined>();
  /** Adds the groups that name one of these; false if there was none to add. */
  const grow = async (of: string[]): Promise<boolean> => {
    const before = groups.size;
    await pool(of, 8, async (p) => {
      if (!since.has(p)) since.set(p, mirroredTime((await read(ledgerPath(p))).data() as LedgerEntry | undefined));
      const after = since.get(p);
      for (const g of await source.manifests(p, after)) {
        if (after !== undefined && g.time <= after) continue;
        groups.set(g.id, g);
        for (const m of g.paths) if (include(m)) all.add(m);
      }
    });
    return groups.size > before;
  };
  for (let pass = 1; ; pass++) {
    // To the end first, then read all documents at once, then look for a group
    // that was committed meanwhile.
    const asked = new Set<string>();
    for (;;) {
      const next = [...all].filter((p) => !asked.has(p));
      if (next.length === 0) break;
      // No use going on: this is more than one transaction holds.
      if (all.size > stopAt) break;
      next.forEach((p) => asked.add(p));
      await grow(next);
    }
    const members = await source.getAll([...all]);
    if (all.size <= stopAt && (await grow([...all])) && pass < 20) continue;
    const changes: Change[] = [];
    /** Leaves out what Flyerbase has already, unless the caller asks for its result. */
    const add = (c: Change) => {
      const has = since.get(c.path);
      if (has === undefined || normTime(c.time) > has || seen.some((s) => s.path === c.path)) changes.push(c);
    };
    const commitOf = (path: string, time: string) => {
      const id = [...groups.values()].find((g) => g.time === time && g.paths.includes(path))?.id;
      return id === undefined ? {} : { commit: id };
    };
    for (const m of members) {
      const origin = "unknown:";
      if (m.exists && m.updateTime) {
        const time = timeOf(m.updateTime);
        add({ path: m.path, data: toFlyerbase(m.data ?? {}) as Data, time, origin, ...commitOf(m.path, time) });
        continue;
      }
      // Gone: the time of the last delete known of, or just after the last write.
      let last: { time: string; deleted: boolean } | undefined;
      const know = (t: string, deleted: boolean) => {
        if (last === undefined || t > last.time) last = { time: t, deleted };
      };
      for (const g of groups.values()) if (g.paths.includes(m.path)) know(g.time, g.deletes.includes(m.path));
      for (const c of seen) if (c.path === m.path) know(normTime(c.time), c.data === null);
      const l = last as { time: string; deleted: boolean } | undefined;
      if (l) add({ path: m.path, data: null, time: l.deleted ? l.time : justAfter(l.time), origin, ...(l.deleted ? commitOf(m.path, l.time) : { inferred: true }) });
    }
    return { groups: [...groups.values()], changes };
  }
}

/** Collecting stops here: far more than fits, and still few enough to record. */
const stopAt = 4 * maxGroupMembers;

/** One nanosecond later. Firestore's own times are whole microseconds, so none is equal. */
function justAfter(t: string): string {
  const [whole, frac] = t.slice(0, -1).split(".");
  return `${whole}.${String(Number(frac) + 1).padStart(9, "0")}Z`;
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
  const members = await currentMembers(source, others, deletes, change.time, change.origin);
  return { group: g, changes: [change, ...members].map((c) => ({ ...c, commit: g.id })) };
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

/** Every reason a GroupRecord can have. */
export const groupReasons: GroupReason[] = ["too_large", "unproven"];

/**
 * A group that could not be mirrored, stored at groupRecordPath(id) until
 * replayGroup has applied it. It holds what a replay needs, so it outlives
 * the manifest.
 */
export interface GroupRecord {
  /** The manifest's id. */
  group: string;
  /**
   * too_large: it needs more than one Flyerbase transaction may hold.
   * unproven: in strict mode, the change is so old that manifests which name
   * its document may have expired.
   */
  reason: GroupReason;
  /** Recorded in strict mode: paths are the documents of every group that must be seen together. */
  strict: boolean;
  /** Set for a group on its way back to Firestore: ReverseBridge.replay applies it, not replayGroup. */
  reverse?: boolean;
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
 * applyGroup mirrors change with the rest of its transaction. A group that
 * can't be mirrored as one is recorded with recordGroup, and nothing of it is
 * written; the GroupError that is thrown is permanent, so do not deliver the
 * change again.
 */
export async function applyGroup(source: GroupSource, mirror: Mirror, change: Change, opts: GroupOptions = {}): Promise<{ group?: Group; results: Result[] }> {
  const time = normTime(change.time);
  const own = await source.manifest(change.path, time);
  if (!own || mirror.recordsOrigins) return applyOwn(source, mirror, change, own, opts);
  // Firestore starts a trigger for each member at about the same time. Those that
  // this process has wait for the first, which writes what they all would.
  let all = underWay.get(mirror);
  if (!all) underWay.set(mirror, (all = new Map()));
  const id = `${own.id} ${time}`;
  for (;;) {
    const first = all.get(id);
    if (!first) break;
    if (first.source !== source || first.include !== opts.include || first.strict !== (opts.strict ?? false)) return applyOwn(source, mirror, change, own, opts);
    // If it failed, this one tries for itself, and the others wait for this one.
    const done = await first.done.catch(() => undefined);
    if (!done) continue;
    const i = done.changes.findIndex((c) => c.path === change.path);
    // Not when this document was written again before the first one read it.
    if (i < 0 || normTime(done.changes[i].time) < time) return applyOwn(source, mirror, change, own, opts);
    const results = done.results.map((r): Result => (r.outcome === "applied" ? { ...r, outcome: "duplicate" } : r));
    return { group: own, results: [results[i], ...results.slice(0, i), ...results.slice(i + 1)] };
  }
  const done = applyOwn(source, mirror, change, own, opts);
  all.set(id, { source, include: opts.include, strict: opts.strict ?? false, done });
  try {
    return await done;
  } finally {
    all.delete(id);
  }
}

interface Applied {
  group?: Group;
  /** What was written, in the order of the results. */
  changes: Change[];
  results: Result[];
}

/** The groups that a mirror is applying now, by id and time. */
const underWay = new WeakMap<Mirror, Map<string, { source: GroupSource; include: GroupOptions["include"]; strict: boolean; done: Promise<Applied> }>>();

/** applyGroup without a look at what other triggers do. own is the change's manifest. */
async function applyOwn(source: GroupSource, mirror: Mirror, change: Change, own: Group | undefined, opts: GroupOptions): Promise<Applied> {
  const time = normTime(change.time);
  const keep: GroupSource = {
    getAll: (paths) => source.getAll(paths),
    manifests: (path, after) => source.manifests(path, after),
    manifest: async () => own,
  };
  try {
    const { group, changes } = opts.strict ? await strictGroupOf(keep, mirror.db, change, opts) : await groupOf(keep, change, opts);
    // Written again since: a later state is published, and this one is told all the same.
    if (changes[0].eventId === undefined) await mirror.recordEvent({ ...change, commit: group?.id });
    return { group, changes, results: await mirror.applyAll(changes) };
  } catch (e) {
    if (e instanceof GroupError && e.group) {
      await mirror.recordEvent({ ...change, commit: own?.id });
      await recordGroup(mirror.db, {
        group: e.group, reason: e.reason, strict: opts.strict ?? false, time, origin: change.origin,
        paths: opts.strict ? e.paths : (own?.paths ?? e.paths), deletes: own?.deletes ?? (change.data === null ? [change.path] : []), members: e.paths.length, limit: maxGroupMembers,
      });
    }
    throw e;
  }
}

export interface ReplayOptions extends GroupOptions {
  /**
   * Give up on one transaction: apply the members in as many as it takes, and
   * accept that an unproven group may have members nobody knows of.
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
  const r = (await readCurrent(mirror.db, ref.path)).data() as GroupRecord | undefined;
  if (!r) throw new Error(`no record of group ${id}`);
  if (r.reverse) throw new Error(`group ${id} is on its way back to Firestore: use ReverseBridge.replay`);
  const paths = r.paths.filter((p) => opts.include?.(p) ?? true);
  if (r.reason === "unproven" && !opts.split) throw new GroupError("unproven", paths, id, `group ${id} may have members that are not known any more: compare the slice with parity, then replay it with split`);
  let changes: Change[];
  if (r.strict || opts.strict) {
    const gone = new Set(r.deletes);
    const seen = r.members === 1 ? paths.map((path) => ({ path, data: gone.has(path) ? null : {}, time: r.time })) : [];
    ({ changes } = await closure(source, mirror.db, paths, [], seen, opts, (path) => readCurrent(mirror.db, path)));
  } else {
    if (!opts.split) checkGroupSize(paths, id);
    changes = (await currentMembers(source, paths, new Set(r.deletes), r.time, r.origin)).map((c) => ({ ...c, commit: r.group }));
  }
  if (!opts.split) checkGroupSize(changes.map((c) => c.path), id);
  const results: Result[] = [];
  for (let i = 0; i < changes.length; i += maxGroupMembers) results.push(...(await mirror.applyAll(changes.slice(i, i + maxGroupMembers).map((c) => ({ ...c, kind: "replay" as const })))));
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

/** What outstandingGroups found. */
export interface OutstandingGroups {
  /** Groups that Flyerbase doesn't have whole yet, those on record included. */
  count: number;
  /** The commit time of the oldest; undefined for none. */
  oldest?: string;
  /** Up to 20 of them, the oldest first. */
  groups: { id: string; time: string; reason?: GroupReason }[];
}

/**
 * outstandingGroups lists the groups that are committed in Firestore and not
 * mirrored yet: those whose triggers have not run or keep failing, and those
 * on record because they can't be mirrored as one. since is how far back
 * manifests are looked at, by default all that are kept.
 */
export async function outstandingGroups(source: GroupSource, db: Flyerbase, opts: GroupOptions & { since?: string } = {}): Promise<OutstandingGroups> {
  const out = new Map<string, { id: string; time: string; reason?: GroupReason }>();
  const manifests = (await source.manifests(undefined, opts.since)).filter((g) => opts.since === undefined || g.time >= normTime(opts.since));
  await pool(manifests, 8, async (g) => {
    for (const p of g.paths) {
      if (!(opts.include?.(p) ?? true) || (await hasMirrored(db, p, g.time))) continue;
      out.set(g.id, { id: g.id, time: g.time });
      return;
    }
  });
  let q = db.collection(conflictCollection).where("reason", "in", groupReasons).limit(300);
  for (;;) {
    const page = await q.get();
    // The list may lag behind the log, and still have a record that was settled.
    await pool(page.docs, 8, async (d) => {
      const r = (await readCurrent(db, d.path)).data() as unknown as GroupRecord | undefined;
      if (r) out.set(r.group, { id: r.group, time: r.time, reason: r.reason });
    });
    if (!page.nextCursor || page.size < 300) break;
    q = db.collection(conflictCollection).where("reason", "in", groupReasons).limit(300).startAfter(page.nextCursor);
  }
  const groups = [...out.values()].sort((a, b) => (a.time < b.time ? -1 : 1));
  return { count: groups.length, oldest: groups[0]?.time, groups: groups.slice(0, 20) };
}

/** Whether Flyerbase has a document's state of time, or a later one. */
async function hasMirrored(db: Flyerbase, path: string, time: string): Promise<boolean> {
  let l = await db.doc(ledgerPath(path)).get({ source: "server" });
  if ((mirroredTime(l.data() as LedgerEntry | undefined) ?? "") >= time) return true;
  // That read may lag behind the log.
  l = await readCurrent(db, ledgerPath(path));
  const entry = l.data() as LedgerEntry | undefined;
  if ((mirroredTime(entry) ?? "") >= time) return true;
  const doc = await db.doc(path).get({ minVersion: l.version, source: "server" });
  return held(doc, entry, l.version).time === "native"; // written on Flyerbase since, which wins
}

/** The outstanding groups as Prometheus text. */
export function groupMetrics(o: OutstandingGroups): string {
  return [
    "# HELP firebase_groups_outstanding Transactions committed in Firestore that Flyerbase does not have whole.",
    "# TYPE firebase_groups_outstanding gauge",
    `firebase_groups_outstanding ${o.count}`,
    "# HELP firebase_groups_oldest_timestamp_seconds When the oldest of them was committed; 0 for none.",
    "# TYPE firebase_groups_oldest_timestamp_seconds gauge",
    `firebase_groups_oldest_timestamp_seconds ${o.oldest ? Math.floor(Date.parse(o.oldest) / 1000) : 0}`,
    "",
  ].join("\n");
}
