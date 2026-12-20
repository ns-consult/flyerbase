// Firestore to Flyerbase: value conversion and trigger events to Changes.
// Structural types only, so this file needs no Firebase SDK.

import type { Data } from "@flyerbase/web";
import type { Change } from "./mirror.js";

/** A Firestore Timestamp, as firebase-admin gives it. */
export interface TimestampLike {
  seconds: number;
  nanoseconds: number;
  toDate(): Date;
}

/** RFC 3339 in UTC with nine fraction digits. */
export function timestampString(t: TimestampLike): string {
  const whole = new Date(t.seconds * 1000).toISOString().slice(0, 19);
  return `${whole}.${String(t.nanoseconds).padStart(9, "0")}Z`;
}

function isTimestamp(v: object): v is TimestampLike {
  const o = v as Partial<TimestampLike>;
  return typeof o.toDate === "function" && typeof o.seconds === "number" && typeof o.nanoseconds === "number";
}

function isGeoPoint(v: object): v is { latitude: number; longitude: number } {
  const o = v as { latitude?: unknown; longitude?: unknown; isEqual?: unknown };
  return typeof o.latitude === "number" && typeof o.longitude === "number" && typeof o.isEqual === "function";
}

function isReference(v: object): v is { path: string } {
  const o = v as { path?: unknown; firestore?: unknown; collection?: unknown };
  return typeof o.path === "string" && o.firestore !== undefined && typeof o.collection === "function";
}

/**
 * toFlyerbase turns a Firestore value into JSON for the Data API:
 *
 *   Timestamp          RFC 3339 string with nanoseconds
 *   GeoPoint           {latitude, longitude}
 *   DocumentReference  its path, e.g. "users/u1"
 *   Bytes (Buffer)     base64 string
 *   NaN, Infinity      null (JSON has no such numbers)
 *
 * Maps and arrays are converted all the way down. The reverse bridge has to
 * map these back by field, since JSON does not say a string was a Timestamp.
 */
export function toFlyerbase(v: unknown): unknown {
  if (v === null || v === undefined) return null;
  if (typeof v === "number") return Number.isFinite(v) ? v : null;
  if (typeof v !== "object") return v;
  if (v instanceof Uint8Array) return Buffer.from(v).toString("base64");
  if (v instanceof Date) return v.toISOString();
  if (Array.isArray(v)) return v.map(toFlyerbase);
  if (isTimestamp(v)) return timestampString(v);
  if (isGeoPoint(v)) return { latitude: v.latitude, longitude: v.longitude };
  if (isReference(v)) return v.path;
  const out: Data = {};
  for (const [k, x] of Object.entries(v)) out[k] = toFlyerbase(x);
  return out;
}

/** The parts of a Firestore DocumentSnapshot the bridge reads. */
export interface SnapshotLike {
  exists: boolean;
  data(): Record<string, unknown> | undefined;
  updateTime?: TimestampLike;
}

/** The parts of an onDocumentWrittenWithAuthContext event the bridge reads. */
export interface WrittenEventLike {
  /** Document path relative to the database, e.g. posts/p1. */
  document: string;
  /** The event time: the commit time of the write. */
  time: string;
  authType?: string;
  authId?: string;
  data?: { before?: SnapshotLike; after?: SnapshotLike };
}

/** The origin of a change: "{authType}:{authId}", e.g. "service_account:bridge@p.iam.gserviceaccount.com". */
export function originOf(e: Pick<WrittenEventLike, "authType" | "authId">): string {
  return `${e.authType ?? "unknown"}:${e.authId ?? ""}`;
}

/**
 * changeFromEvent turns a Firestore write event into a Change. The commit
 * time is the new snapshot's updateTime (nanoseconds); for a delete, the
 * event time.
 */
export function changeFromEvent(e: WrittenEventLike): Change {
  const after = e.data?.after;
  const exists = after?.exists === true;
  return {
    path: e.document,
    data: exists ? (toFlyerbase(after!.data() ?? {}) as Data) : null,
    time: exists && after!.updateTime ? timestampString(after!.updateTime) : e.time,
    origin: originOf(e),
  };
}
