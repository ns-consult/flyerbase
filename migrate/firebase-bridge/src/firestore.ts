// Firestore to Flyerbase: value conversion and trigger events to Changes.
// Structural types only, so this file needs no Firebase SDK.

import { Bytes, GeoPoint, Timestamp, type Data } from "@flyerbase/web";
import type { Change } from "./mirror.js";

/**
 * A document reference read from Firestore, by its path. The mirror turns
 * it into a Flyerbase DocumentReference when it writes, so it is stored as a
 * reference (ADR-0016) without this module needing a client.
 */
export class RefPath {
  constructor(readonly path: string) {}
}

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

function isVector(v: object): v is { toArray(): number[] } {
  const o = v as { toArray?: unknown; isEqual?: unknown };
  return typeof o.toArray === "function" && typeof o.isEqual === "function";
}

/** The numbers of a vector as Firestore and Flyerbase store one, or undefined for anything else. */
export function vectorValues(v: unknown): unknown[] | undefined {
  const o = v as { __type__?: unknown; value?: unknown } | null | undefined;
  return typeof o === "object" && o?.__type__ === "__vector__" && Array.isArray(o.value) ? o.value : undefined;
}

/**
 * toFlyerbase turns a Firestore value into the web SDK's value types, which
 * it writes with the Data API's type map (ADR-0016), so they keep their
 * Firestore types:
 *
 *   Timestamp, Date    Timestamp (Flyerbase keeps microseconds, as Firestore does)
 *   GeoPoint           GeoPoint
 *   DocumentReference  RefPath, a reference by path, e.g. "users/u1"
 *   Bytes (Buffer)     Bytes
 *   VectorValue        a map {__type__: "__vector__", value: [...]}, as Firestore stores it
 *   NaN, Infinity      null (JSON has no such numbers)
 *
 * Maps and arrays are converted all the way down.
 */
export function toFlyerbase(v: unknown): unknown {
  if (v === null || v === undefined) return null;
  if (typeof v === "number") return Number.isFinite(v) ? v : null;
  if (typeof v !== "object") return v;
  if (v instanceof Timestamp || v instanceof Bytes || v instanceof GeoPoint || v instanceof RefPath) return v;
  if (v instanceof Uint8Array) return Bytes.fromUint8Array(v);
  if (v instanceof Date) return Timestamp.fromDate(v);
  if (Array.isArray(v)) return v.map(toFlyerbase);
  if (isTimestamp(v)) return new Timestamp(v.seconds, Math.floor(v.nanoseconds / 1000) * 1000);
  if (isGeoPoint(v)) return new GeoPoint(v.latitude, v.longitude);
  if (isReference(v)) return new RefPath(v.path);
  if (isVector(v)) return { __type__: "__vector__", value: v.toArray().map(toFlyerbase) };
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
  /** The event's id: the same each time it is delivered. */
  id?: string;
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

function imageOf(s: SnapshotLike | undefined): { data: Data; time: string } | null {
  return s?.exists && s.updateTime ? { data: toFlyerbase(s.data() ?? {}) as Data, time: timestampString(s.updateTime) } : null;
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
    ...(e.id === undefined ? {} : { eventId: e.id, before: imageOf(e.data?.before) }),
  };
}
