// Where a mirrored change came from: the Firestore write behind a Flyerbase
// event, and who made it (docs/migrating-from-firebase.md, "4. Move triggers
// and functions"). The ledger has only the latest value of a document, so a
// handler that runs late would find a later writer there.

import type { Flyerbase } from "@flyerbase/web";
import { changeFromEvent, type WrittenEventLike } from "./firestore.js";
import { hashData, normTime, readCurrent, type ChangeKind } from "./mirror.js";
import { bridgeWorkload, changeFromDocumentEvent, type DocumentEvent } from "./reverse.js";
import { eventCollection, originCollection, sourceKey, type OriginRecord, type SourceEvent } from "./origin-records.js";

/** The person or service that made a change, or that nobody can say. */
export type Actor = { known: true; type: string; id: string } | { known: false; reason: string };

/** The original write behind a change, the same for a Cloud Function and a Flyerbase Function. */
export interface SourceContext {
  /**
   * Names the original write. A handler on Firebase and one on Flyerbase get
   * the same key for it, so use it as the idempotency key of side effects.
   */
  key: string;
  /** Where it was written: the Firestore database, or "flyerbase". */
  source: string;
  path: string;
  /**
   * live: a change as it happened. backfill: an existing document that was
   * copied. repair: a value the bridges copied to make both sides agree.
   * replay: a recorded group applied later. unknown: Flyerbase has no record.
   */
  kind: ChangeKind | "unknown";
  /** The original commit time; undefined if it isn't known. */
  time?: string;
  /** The group of its transaction, for a writer that records them: the same for every member. */
  commit?: string;
  /** The id of the Firestore trigger's event, once that was delivered. */
  eventId?: string;
  /** Who made the original write. */
  actor: Actor;
  /** Who wrote it here, as Flyerbase or Firestore authenticated them. */
  executor: string;
}

function actorOf(origin: string | undefined, otherwise: string): Actor {
  const i = origin?.indexOf(":") ?? -1;
  if (!origin || i <= 0 || origin.startsWith("unknown:")) return { known: false, reason: otherwise };
  return { known: true, type: origin.slice(0, i), id: origin.slice(i + 1) };
}

/**
 * sourceOfTrigger is the context of a Firestore trigger's event. source is
 * the same name the bridge's Mirror has in its origins option.
 */
export function sourceOfTrigger(event: WrittenEventLike, source: string): SourceContext {
  const c = changeFromEvent(event);
  const time = normTime(c.time);
  return {
    key: sourceKey(source, c.path, time), source, path: c.path, kind: "live", time, eventId: event.id,
    actor: actorOf(c.origin, "Firestore named nobody"), executor: c.origin,
  };
}

/**
 * sourceOfEvent finds the original write of a Flyerbase document event. A
 * write made on Flyerbase is its own original. For one that the bridge made it
 * reads the record that was committed with it, so a delay, a later write or a
 * delete doesn't change the answer. db needs to read _mirror_origins and
 * _mirror_events.
 */
export async function sourceOfEvent(db: Flyerbase, e: DocumentEvent): Promise<SourceContext> {
  const change = changeFromDocumentEvent(e);
  const { path, origin: executor } = change;
  const version = Number(e.sequence);
  if (!Number.isFinite(version)) throw new Error(`${path}: the event has no sequence`);
  const own = { key: sourceKey("flyerbase", path, String(version)), source: "flyerbase", path, executor };
  if (executor !== bridgeWorkload) return { ...own, kind: "live", time: normTime(change.time), actor: actorOf(executor, "the event names nobody") };

  // A record's seq is before its writes and after the ones before them, so the
  // last record with an earlier seq is the one of this version.
  const found = await db.collection(originCollection).where("paths", "array-contains", path).where("seq", "<", version).orderBy("seq", "desc").limit(1).get({ minVersion: version });
  const m = (found.docs[0]?.data() as OriginRecord | undefined)?.members.find((x) => x.path === path);
  // Written by a bridge that kept no records, after one that did.
  if (!m || m.hash !== hashData(change.data)) return { ...own, kind: "unknown", actor: { known: false, reason: "no record of where the change came from" } };

  let key = m.key;
  let ev = (await readCurrent(db, `${eventCollection}/${key}`)).data() as SourceEvent | undefined;
  if (m.inferred && !ev) {
    // Known to be gone before its trigger came. The first delete since is it.
    // Strong, since a plain query may not have the trigger's record yet, and a handler asks only once.
    const later = await db.collection(eventCollection).where("path", "==", path).where("deleted", "==", true).where("time", ">=", m.time).orderBy("time").limit(1).get({ consistency: "strong" });
    ev = later.docs[0]?.data() as SourceEvent | undefined;
    if (ev) key = later.docs[0].id;
  }
  const none = m.kind === "backfill" ? "copied by the backfill, which can't tell who wrote it" : "its Firestore trigger has not been mirrored yet";
  return {
    key, source: m.source, path, executor, kind: m.kind,
    time: m.inferred && !ev ? undefined : (ev?.time ?? m.time),
    commit: ev?.commit ?? m.commit, eventId: ev?.eventId,
    actor: actorOf(ev?.origin ?? m.origin, none),
  };
}
