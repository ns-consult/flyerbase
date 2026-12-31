// The data of a Firestore event as Firebase sends it to a function: a
// google.events.cloud.firestore.v1.DocumentEventData in protobuf. Every version
// of firebase-functions reads this form and makes its snapshots out of it; the
// JSON form loses a document's path in the versions before 7.

import { Bytes, GeoPoint, Timestamp, type Data } from "@flyerbase/web";
import { RefPath, vectorValues } from "./firestore.js";

/** A document as the event has it. */
export interface EventDocument {
  /** projects/{p}/databases/{d}/documents/{path} */
  name: string;
  /** Values of @flyerbase/web's classes, and RefPath for a reference. */
  data: Data;
  /** Its createTime and updateTime. */
  time: Timestamp;
}

const varint = (n: bigint): Buffer => {
  const out: number[] = [];
  for (n = BigInt.asUintN(64, n); n > 0x7fn; n >>= 7n) out.push(Number(n & 0x7fn) | 0x80);
  return Buffer.from([...out, Number(n)]);
};
const int = (field: number, n: number | bigint) => Buffer.concat([varint(BigInt(field << 3)), varint(BigInt(n))]);
const bytes = (field: number, b: Uint8Array) => Buffer.concat([varint(BigInt((field << 3) | 2)), varint(BigInt(b.length)), b]);
const text = (field: number, s: string) => bytes(field, Buffer.from(s));
const double = (field: number, n: number) => {
  const b = Buffer.alloc(8);
  b.writeDoubleLE(n);
  return Buffer.concat([varint(BigInt((field << 3) | 1)), b]);
};
const timestamp = (field: number, t: Timestamp) => bytes(field, Buffer.concat([int(1, t.seconds), int(2, t.nanoseconds)]));

/** A map<string, Value>. */
const fields = (field: number, data: Data, database: string): Buffer =>
  Buffer.concat(Object.entries(data).map(([k, v]) => bytes(field, Buffer.concat([text(1, k), bytes(2, value(v, database))]))));

/** A google.firestore.v1.Value. */
function value(v: unknown, database: string): Buffer {
  if (v === null || v === undefined) return int(11, 0);
  if (typeof v === "boolean") return int(1, v ? 1 : 0);
  if (typeof v === "number") return Number.isSafeInteger(v) ? int(2, v) : double(3, v);
  if (typeof v === "string") return text(17, v);
  if (v instanceof RefPath) return text(5, `${database}/documents/${v.path}`);
  if (v instanceof GeoPoint) return bytes(8, Buffer.concat([double(1, v.latitude), double(2, v.longitude)]));
  if (v instanceof Timestamp) return timestamp(10, v);
  if (v instanceof Bytes) return bytes(18, v.toUint8Array());
  if (Array.isArray(v)) return bytes(9, Buffer.concat(v.map((x) => bytes(1, value(x, database)))));
  const vector = vectorValues(v);
  if (vector) {
    // The SDKs read a vector's numbers as doubles only, also whole ones.
    const list = bytes(9, Buffer.concat(vector.map((x) => bytes(1, typeof x === "number" ? double(3, x) : value(x, database)))));
    return bytes(6, Buffer.concat([["__type__", text(17, "__vector__")] as const, ["value", list] as const].map(([k, x]) => bytes(1, Buffer.concat([text(1, k), bytes(2, x)])))));
  }
  return bytes(6, fields(1, v as Data, database));
}

function document(d: EventDocument): Buffer {
  const database = d.name.slice(0, d.name.indexOf("/documents/"));
  return Buffer.concat([text(1, d.name), fields(2, d.data, database), timestamp(3, d.time), timestamp(4, d.time)]);
}

/** The event's data: the document after the change, before it, or both. */
export function documentEventData(d: { value?: EventDocument; oldValue?: EventDocument }): Buffer {
  return Buffer.concat([...(d.value ? [bytes(1, document(d.value))] : []), ...(d.oldValue ? [bytes(2, document(d.oldValue))] : [])]);
}
