// The feed of Firestore writes, for functions that act on each transition
// rather than on the latest state (docs/migrating-from-firebase.md, "4. Move
// triggers and functions"). The mirror keeps one record for each write in
// _mirror_events, whether or not the write won.

import { FlyerbaseError, type Data, type Flyerbase } from "@flyerbase/web";
import { timestampString } from "./firestore.js";
import { normTime, readCurrent } from "./mirror.js";
import { eventCollection, originCollection, type SourceEvent } from "./origin-records.js";
import type { SourceDoc } from "./backfill.js";
import { pool } from "./pool.js";
import { changeFromDocumentEvent, type DocumentEvent } from "./reverse.js";

/** One Firestore write, with the document before and after it. */
export interface Transition extends SourceEvent {
  /** Names the write: the idempotency key of what a function does about it. */
  key: string;
  type: "created" | "updated" | "deleted";
}

/** The value before the write was too large to keep beside the one after it; see beforeOf. */
export function beforeOmitted(t: Transition): boolean {
  return t.beforeKey !== undefined && t.before === undefined;
}

/** The document before the write, from the previous write's record if this one doesn't hold it. */
export async function beforeOf(db: Flyerbase, t: Transition): Promise<Data | undefined> {
  if (!beforeOmitted(t)) return t.before;
  const prev = (await readCurrent(db, `${eventCollection}/${t.beforeKey}`)).data() as SourceEvent | undefined;
  if (!prev?.after) throw new Error(`${t.path}: the value before ${t.time} was too large to keep, and there is no record of the write that made it`);
  return prev.after;
}

/**
 * transitionOf reads the write from the event of a Function whose trigger is
 * _mirror_events/{key}, created. It is undefined for a record without values,
 * from before the feed began, and for a write of the reverse bridge: that
 * change happened on Flyerbase and has an event of its own there.
 */
export function transitionOf(e: DocumentEvent): Transition | undefined {
  const { path, data } = changeFromDocumentEvent(e);
  const [coll, key] = path.split("/");
  if (coll !== eventCollection) throw new Error(`${path} is not in ${eventCollection}`);
  const r = data as unknown as SourceEvent | null;
  return r?.type === undefined || r.echo ? undefined : { ...r, key, type: r.type };
}

export interface FeedRange {
  /** Commit times, RFC 3339: from since on, and before until. */
  since: string | Date;
  until?: string | Date;
  /** Only this document's. */
  path?: string;
  /** Writes of the reverse bridge too; default false. */
  echoes?: boolean;
  pageSize?: number;
}

/**
 * transitions reads the feed again, in the order of the commit times. A
 * write whose trigger was late is found at its own place, so read a range that
 * is over only once its triggers have run.
 */
export async function* transitions(db: Flyerbase, range: FeedRange): AsyncGenerator<Transition> {
  const size = range.pageSize ?? 300;
  let q = db.collection(eventCollection).where("time", ">=", normTime(range.since)).orderBy("time").limit(size);
  if (range.until !== undefined) q = q.where("time", "<", normTime(range.until));
  if (range.path !== undefined) q = q.where("path", "==", range.path);
  for (let page = q; ; ) {
    const res = await page.get({ source: "server" });
    for (const d of res.docs) {
      const r = d.data() as unknown as SourceEvent;
      if (r.type !== undefined && (range.echoes || !r.echo)) yield { ...r, key: d.id, type: r.type };
    }
    if (!res.nextCursor || res.size < size) return;
    page = q.startAfter(res.nextCursor);
  }
}

/** A write that the feed should have and doesn't. */
export interface MissingTransition {
  path: string;
  /** Its commit time, if the write after it says so. */
  time?: string;
  /** It lies after this write, */
  after?: string;
  /** and before this one; undefined for the present. */
  before?: string;
}

export interface FeedReport {
  transitions: number;
  paths: number;
  /** Empty if every write in the range is there. */
  missing: MissingTransition[];
}

export interface CheckFeedOptions extends Omit<FeedRange, "echoes" | "path"> {
  /** Reads Firestore, to find a missing last write of a document. */
  source?: { get(path: string): Promise<SourceDoc | undefined> };
}

/**
 * checkFeed looks for writes that never reached the feed. Each record names
 * the commit time of the value it replaced, so a document's records must form
 * a chain. The value before a document's first record may be older than since.
 * It can't see a document that has no record at all: compare those with parity.
 */
export async function checkFeed(db: Flyerbase, opts: CheckFeedOptions): Promise<FeedReport> {
  const since = normTime(opts.since);
  const until = opts.until === undefined ? undefined : normTime(opts.until);
  const last = new Map<string, Transition>();
  const missing: MissingTransition[] = [];
  let count = 0;
  for await (const t of transitions(db, { since, until, pageSize: opts.pageSize, echoes: true })) {
    count++;
    const prev = last.get(t.path);
    last.set(t.path, t);
    if (!prev) {
      if (t.beforeTime !== undefined && t.beforeTime >= since) missing.push({ path: t.path, time: t.beforeTime, before: t.time });
    } else if (t.beforeTime !== (prev.type === "deleted" ? undefined : prev.time)) {
      missing.push({ path: t.path, time: t.beforeTime, after: prev.time, before: t.time });
    }
  }
  if (opts.source) {
    await pool([...last.values()], 8, async (t) => {
      const now = await opts.source!.get(t.path);
      const time = now && normTime(typeof now.updateTime === "string" ? now.updateTime : timestampString(now.updateTime));
      if (until !== undefined && time !== undefined && time >= until) return; // written after the range
      if (time !== (t.type === "deleted" ? undefined : t.time)) missing.push({ path: t.path, time, after: t.time });
    });
  }
  return { transitions: count, paths: last.size, missing };
}

/** The report as Prometheus text. */
export function feedMetrics(r: FeedReport): string {
  return [
    "# HELP firebase_feed_missing Firestore writes that the feed should have and doesn't.",
    "# TYPE firebase_feed_missing gauge",
    `firebase_feed_missing ${r.missing.length}`,
    "",
  ].join("\n");
}

/**
 * Which side's function acts on a write, when a function moves at a boundary.
 * Both sides decide by the write's commit time, which never changes, so
 * neither a delay nor a retry makes both act, or none. Choose a boundary that
 * is still ahead when the last of the two is deployed.
 */
export function handledBy(time: string | Date, boundary: string | Date): "firebase" | "flyerbase" {
  return normTime(time) < normTime(boundary) ? "firebase" : "flyerbase";
}

export interface HandoffReport {
  expected: number;
  /** Writes that nobody acted on. */
  missing: string[];
  /** Writes acted on more than once. */
  duplicate: string[];
  /** Acted on, but not in the feed. */
  unexpected: string[];
}

/** checkHandoff compares the keys a sink recorded, one for each effect, with the writes that should have had one. */
export async function checkHandoff(expected: AsyncIterable<{ key: string }> | Iterable<{ key: string }>, done: Iterable<string>): Promise<HandoffReport> {
  const times = new Map<string, number>();
  for (const k of done) times.set(k, (times.get(k) ?? 0) + 1);
  const out: HandoffReport = { expected: 0, missing: [], duplicate: [...times].filter(([, n]) => n > 1).map(([k]) => k), unexpected: [] };
  const known = new Set<string>();
  for await (const { key } of expected) {
    known.add(key);
    if (!times.has(key)) out.missing.push(key);
  }
  out.expected = known.size;
  out.unexpected = [...times.keys()].filter((k) => !known.has(k));
  return out;
}

/**
 * pruneRecords deletes the records of where changes came from, and the feed
 * with them, that were written before a time. A handler that asks for an
 * older change gets kind "unknown", and an older transition is gone for good.
 */
export async function pruneRecords(db: Flyerbase, before: string | Date): Promise<number> {
  let n = 0;
  for (const coll of [eventCollection, originCollection]) {
    for (;;) {
      const page = await db.collection(coll).where("at", "<", normTime(before)).limit(300).get({ source: "server" });
      if (page.empty) break;
      const batch = db.batch();
      for (const d of page.docs) batch.delete(db.doc(d.path));
      let version = 0;
      try {
        version = Math.max(...(await batch.commit()).writes.map((w) => w.version));
      } catch (e) {
        // Another run was faster, or this page was read before the last one's deletes.
        if (!(e instanceof FlyerbaseError) || e.status !== 404) throw e;
        await new Promise((r) => setTimeout(r, 50));
        continue;
      }
      n += page.size;
      await db.collection(coll).limit(1).get({ minVersion: version });
    }
  }
  return n;
}
