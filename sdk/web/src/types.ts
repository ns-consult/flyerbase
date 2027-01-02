// Firestore value types (ADR-0016, docs/data-api.md "Value types"). Data is
// sent and stored as plain JSON in canonical encodings, with a type map that
// names, by field path, the values that are not plain JSON. This file turns
// Timestamp, Bytes, GeoPoint, Date and document references into that form
// on writes and back on reads.

import { formatFieldPath } from "./match.js";

type Data = { [field: string]: unknown };
/** A document's type map: field path (array positions as bare numbers) to type. */
export type TypeMap = Record<string, string>;

/** A point in time with nanosecond precision, as Firestore's Timestamp. Stored to the microsecond. */
export class Timestamp {
  constructor(
    readonly seconds: number,
    readonly nanoseconds: number,
  ) {
    if (!Number.isInteger(seconds) || !Number.isInteger(nanoseconds) || nanoseconds < 0 || nanoseconds >= 1e9) {
      throw new Error(`Timestamp(${seconds}, ${nanoseconds}): nanoseconds must be an integer in [0, 1e9)`);
    }
  }
  static now(): Timestamp {
    return Timestamp.fromMillis(Date.now());
  }
  static fromDate(d: Date): Timestamp {
    return Timestamp.fromMillis(d.getTime());
  }
  static fromMillis(ms: number): Timestamp {
    const seconds = Math.floor(ms / 1000);
    return new Timestamp(seconds, Math.round((ms - seconds * 1000) * 1e6));
  }
  toDate(): Date {
    return new Date(this.toMillis());
  }
  toMillis(): number {
    return this.seconds * 1000 + this.nanoseconds / 1e6;
  }
  isEqual(o: Timestamp): boolean {
    return o instanceof Timestamp && o.seconds === this.seconds && o.nanoseconds === this.nanoseconds;
  }
  /** Compares as a string with the same order as the time, so < and > work. */
  valueOf(): string {
    return toRFC3339(this);
  }
  toString(): string {
    return `Timestamp(seconds=${this.seconds}, nanoseconds=${this.nanoseconds})`;
  }
}

/** Binary data, as Firestore's Bytes. */
export class Bytes {
  private constructor(private readonly b: Uint8Array) {}
  static fromUint8Array(a: Uint8Array): Bytes {
    return new Bytes(new Uint8Array(a));
  }
  static fromBase64String(s: string): Bytes {
    const bin = atob(s);
    const a = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) a[i] = bin.charCodeAt(i);
    return new Bytes(a);
  }
  toUint8Array(): Uint8Array {
    return new Uint8Array(this.b);
  }
  toBase64(): string {
    let bin = "";
    for (const c of this.b) bin += String.fromCharCode(c);
    return btoa(bin);
  }
  isEqual(o: Bytes): boolean {
    return o instanceof Bytes && o.toBase64() === this.toBase64();
  }
}

/** A latitude and longitude, as Firestore's GeoPoint. */
export class GeoPoint {
  constructor(
    readonly latitude: number,
    readonly longitude: number,
  ) {
    if (!(latitude >= -90 && latitude <= 90) || !(longitude >= -180 && longitude <= 180)) {
      throw new Error(`GeoPoint(${latitude}, ${longitude}): latitude must be in [-90, 90] and longitude in [-180, 180]`);
    }
  }
  isEqual(o: GeoPoint): boolean {
    return o instanceof GeoPoint && o.latitude === this.latitude && o.longitude === this.longitude;
  }
}

/** UTC RFC 3339 with six fraction digits, the Data API's timestamp form. */
function toRFC3339(t: Timestamp): string {
  const base = new Date(t.seconds * 1000).toISOString().slice(0, 19);
  return `${base}.${String(Math.floor(t.nanoseconds / 1000)).padStart(6, "0")}Z`;
}

function fromRFC3339(s: string): Timestamp | undefined {
  const m = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(Z|[+-]\d\d:\d\d)$/.exec(s);
  if (!m) return undefined;
  const ms = Date.parse(`${m[1]}${m[3]}`);
  if (Number.isNaN(ms)) return undefined;
  return new Timestamp(ms / 1000, Number((m[2] ?? "").padEnd(9, "0")));
}

/**
 * What a write may have in place of a value, in any map of its data: made by
 * serverTimestamp(), increment(), arrayUnion(), arrayRemove() and deleteField().
 */
export class FieldValue {
  /** @internal */
  constructor(
    readonly op: "serverTimestamp" | "increment" | "arrayUnion" | "arrayRemove" | "deleteField",
    readonly operand?: number | unknown[],
  ) {}
}

/** Something that encodes as a document reference: its path. */
export interface RefLike {
  readonly path: string;
}

/**
 * A value of one of Firebase's classes as this SDK's, and any other as it is.
 * They are known by their methods, which no data has: an app that moves over
 * piece by piece still has some, and as plain maps they would be stored wrongly.
 */
function fromFirebase(v: unknown): unknown {
  if (v === null || typeof v !== "object" || v instanceof Timestamp || v instanceof Bytes || v instanceof GeoPoint) return v;
  if (v instanceof FieldValue) throw new Error(`${v.op}() can't be in a list or a filter`);
  const o = v as Record<string, unknown>;
  if (typeof o.toDate === "function" && typeof o.seconds === "number" && typeof o.nanoseconds === "number") return new Timestamp(o.seconds, o.nanoseconds);
  if (typeof o.toBase64 === "function" && typeof o.toUint8Array === "function") return Bytes.fromUint8Array(o.toUint8Array() as Uint8Array);
  if (typeof o.isEqual === "function") {
    if (typeof o.latitude === "number" && typeof o.longitude === "number") return new GeoPoint(o.latitude, o.longitude);
    if (typeof o.toArray === "function") return { __type__: "__vector__", value: o.toArray() };
  }
  if (typeof o._methodName === "string" && Object.getPrototypeOf(v) !== Object.prototype && Object.getPrototypeOf(v) !== null) {
    const inList = o._methodName === "serverTimestamp" || o._methodName === "deleteField";
    throw new Error(inList ? `${o._methodName}() can't be in a list or a filter` : `${o._methodName}() of Firebase: take ${o._methodName}() of @flyerbase/web`);
  }
  return v;
}

/**
 * The plain JSON form of one value and the types under it, keyed by paths
 * relative to it ("" for the value itself). isRef recognizes a document
 * reference.
 */
export function encodeValue(v: unknown, isRef: (v: unknown) => v is RefLike, at: string, types: TypeMap): unknown {
  const join = (seg: string) => (at === "" ? seg : `${at}.${seg}`);
  if (v instanceof Date) v = Timestamp.fromDate(v);
  else v = fromFirebase(v);
  if (v instanceof Timestamp) {
    types[at] = "timestamp";
    return toRFC3339(v);
  }
  if (v instanceof Uint8Array) v = Bytes.fromUint8Array(v);
  if (v instanceof Bytes) {
    types[at] = "bytes";
    return v.toBase64();
  }
  if (v instanceof GeoPoint) {
    types[at] = "geopoint";
    return { latitude: v.latitude, longitude: v.longitude };
  }
  if (isRef(v)) {
    types[at] = "reference";
    return v.path;
  }
  if (typeof v === "number" && !Number.isFinite(v)) {
    types[at] = "double"; // JSON has no NaN or infinities
    return String(v);
  }
  if (Array.isArray(v)) return v.map((e, i) => encodeValue(e, isRef, join(String(i)), types));
  if (v !== null && typeof v === "object") {
    const out: Data = {};
    for (const [k, e] of Object.entries(v)) out[k] = encodeValue(e, isRef, join(formatFieldPath([k])), types);
    return out;
  }
  return v;
}

/**
 * Data as the Data API takes it, and its type map. With fieldPaths, each
 * top-level key is a field path (an update), used as it is in the map.
 */
export function encodeData(
  data: Data,
  isRef: (v: unknown) => v is RefLike,
  fieldPaths = false,
): { data: Data; types: TypeMap } {
  const types: TypeMap = {};
  const out: Data = {};
  for (const [k, v] of Object.entries(data)) {
    out[k] = v === undefined ? undefined : encodeValue(v, isRef, fieldPaths ? k : formatFieldPath([k]), types);
  }
  return { data: out, types };
}

/** A filter's value in its plain JSON form, and the types of the values that are NaN or an infinity. */
export function encodeFilterValue(v: unknown, isRef: (v: unknown) => v is RefLike): { value: unknown; types?: TypeMap } {
  const all: TypeMap = {};
  const value = encodeValue(v, isRef, "value", all);
  const doubles = Object.entries(all).filter(([, t]) => t === "double");
  return { value, ...(doubles.length > 0 && { types: Object.fromEntries(doubles) }) };
}

/** The segments of a type map key: backtick-quoted or plain, digits are array positions. */
export function typePath(k: string): string[] {
  const segs: string[] = [];
  let i = 0;
  while (i <= k.length) {
    let seg = "";
    if (k[i] === "`") {
      i++;
      while (i < k.length && k[i] !== "`") {
        if (k[i] === "\\") i++;
        seg += k[i++];
      }
      i += 2; // closing backtick and dot
    } else {
      let j = k.indexOf(".", i);
      if (j < 0) j = k.length;
      seg = k.slice(i, j);
      i = j + 1;
    }
    segs.push(seg);
  }
  return segs;
}

/** data with the values its type map names turned back into their classes. */
export function decodeData(data: Data, types: TypeMap | undefined, ref: (path: string) => unknown): Data {
  if (!types) return data;
  for (const [k, t] of Object.entries(types)) {
    const segs = typePath(k);
    let parent: unknown = data;
    for (const s of segs.slice(0, -1)) {
      parent = parent !== null && typeof parent === "object" ? (parent as Data)[s] : undefined;
    }
    if (parent === null || typeof parent !== "object") continue;
    const last = segs[segs.length - 1];
    const v = (parent as Data)[last];
    let out: unknown;
    switch (t) {
      case "timestamp":
        out = typeof v === "string" ? fromRFC3339(v) : undefined;
        break;
      case "bytes":
        out = typeof v === "string" ? Bytes.fromBase64String(v) : undefined;
        break;
      case "geopoint": {
        const g = v as { latitude?: unknown; longitude?: unknown } | null;
        out = g && typeof g.latitude === "number" && typeof g.longitude === "number" ? new GeoPoint(g.latitude, g.longitude) : undefined;
        break;
      }
      case "double":
        out = typeof v === "string" ? Number(v) : undefined;
        break;
      case "reference":
        out = typeof v === "string" ? ref(v) : undefined;
        break;
    }
    if (out !== undefined) (parent as Data)[last] = out;
  }
  return data;
}

function meets(a: string[], b: string[]): boolean {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) if (a[i] !== b[i]) return false;
  return true;
}

/**
 * The type map after a local write, as the Data API computes it: a create
 * or set takes the write's map; an update keeps the entries its mask does
 * not touch and takes the write's.
 */
export function nextTypes(op: string, old: TypeMap | undefined, given: TypeMap | undefined, mask: string[]): TypeMap | undefined {
  let out: TypeMap = {};
  if (op === "update") {
    const masks = mask.map(typePath);
    for (const [k, t] of Object.entries(old ?? {})) {
      const s = typePath(k);
      if (!masks.some((m) => meets(s, m))) out[k] = t;
    }
    out = { ...out, ...given };
  } else {
    out = { ...given };
  }
  return Object.keys(out).length > 0 ? out : undefined;
}
