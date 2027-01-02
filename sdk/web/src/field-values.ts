// Values that a write gives a field by what it holds at the commit, such as
// increment(1), and what they come to while the server hasn't answered.

import type { Data } from "./index.js";
import { formatFieldPath } from "./match.js";
import { FieldValue, Timestamp, encodeValue, typePath, type RefLike, type TypeMap } from "./types.js";

export { FieldValue };

/** The time at which the server commits the write, the same for all writes of a batch or transaction. */
export function serverTimestamp(): FieldValue {
  return new FieldValue("serverTimestamp");
}

/** Adds n to the number that the field holds, or to 0. Clients that count at once all count. */
export function increment(n: number): FieldValue {
  if (!Number.isFinite(n)) throw new Error(`increment(${n}): not a number to add`);
  return new FieldValue("increment", n);
}

/** Adds to the list in the field those of the values that it lacks. What isn't a list becomes one. */
export function arrayUnion(...values: unknown[]): FieldValue {
  return new FieldValue("arrayUnion", values);
}

/** Removes every copy of the values from the list in the field. */
export function arrayRemove(...values: unknown[]): FieldValue {
  return new FieldValue("arrayRemove", values);
}

/** Removes the field: in update(), and in set() with merge. */
export function deleteField(): FieldValue {
  return new FieldValue("deleteField");
}

/** A field transform, as the Data API takes it. */
export interface Transform {
  field: string;
  op: "serverTimestamp" | "increment" | "arrayUnion" | "arrayRemove";
  value?: unknown;
  types?: TypeMap;
  /**
   * Not sent: the field's value afterwards as far as it is known. A server
   * time is this device's until the server has answered.
   */
  result?: unknown;
}

/** v as a FieldValue if it is one, also of those of Firebase's that tell what they are. */
function fieldValue(v: unknown): FieldValue | undefined {
  if (v instanceof FieldValue) return v;
  if (v === null || typeof v !== "object" || isMap(v)) return undefined;
  const name = (v as { _methodName?: unknown })._methodName;
  return name === "serverTimestamp" || name === "deleteField" ? new FieldValue(name) : undefined;
}

const isMap = (v: unknown): v is Data => {
  if (v === null || typeof v !== "object") return false;
  const proto: unknown = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
};

/**
 * A write's data without its field values, and the transforms they stand for.
 * The data of an update or a merge has field paths for keys, and undefined
 * for a field to remove.
 */
export function takeFieldValues(
  op: "create" | "set" | "update" | "merge",
  data: Data,
  isRef: (v: unknown) => v is RefLike,
): { data: Data; transforms: Transform[] } {
  const transforms: Transform[] = [];
  const transform = (field: string, f: FieldValue) => {
    if (f.op === "deleteField") throw new Error(`${field}: deleteField() goes at the top of an update, or in a set with merge`);
    const t: Transform = { field, op: f.op };
    if (f.op === "serverTimestamp") t.result = encodeValue(Timestamp.now(), isRef, "", {});
    else if (f.op === "increment") t.value = f.operand;
    else {
      const types: TypeMap = {};
      t.value = encodeValue(f.operand, isRef, "value", types);
      if (Object.keys(types).length > 0) t.types = types;
    }
    transforms.push(t);
  };
  const at = (prefix: string, k: string) => (prefix === "" ? "" : prefix + ".") + formatFieldPath([k]);

  /** A map without its field values. */
  const strip = (m: Data, prefix: string): Data => {
    const out: Data = {};
    for (const [k, v] of Object.entries(m)) {
      const f = fieldValue(v);
      if (f) transform(at(prefix, k), f);
      else out[k] = isMap(v) && !isRef(v) ? strip(v, at(prefix, k)) : v;
    }
    return out;
  };
  if (op === "create" || op === "set") return { data: strip(data, ""), transforms };

  const out: Data = {};
  if (op === "update") {
    for (const [k, v] of Object.entries(data)) {
      const f = fieldValue(v);
      if (f?.op === "deleteField") out[k] = undefined;
      else if (f) transform(k, f);
      else out[k] = isMap(v) && !isRef(v) ? strip(v, k) : v;
    }
    return { data: out, transforms };
  }
  // A merge writes every leaf of its data, and keeps what is beside them.
  const leaves = (m: Data, prefix: string) => {
    for (const [k, v] of Object.entries(m)) {
      const path = at(prefix, k);
      const f = fieldValue(v);
      if (f?.op === "deleteField") out[path] = undefined;
      else if (f) transform(path, f);
      else if (isMap(v) && !isRef(v) && Object.keys(v).length > 0) leaves(v, path);
      else out[path] = v;
    }
  };
  leaves(data, "");
  return { data: out, transforms };
}

/** The transforms with the values that the server answered; it has none for lists. */
export function withResults(transforms: Transform[], results: unknown[] | undefined): Transform[] {
  return transforms.map((t, i) => (results?.[i] === undefined || results[i] === null ? t : { ...t, result: results[i] }));
}

/** The transform as it is sent. */
export function wireTransform({ result: _, ...t }: Transform): Omit<Transform, "result"> {
  return t;
}

/** What t makes of cur, the value in its field, and the type map entries of that. */
export function transformed(t: Transform, cur: unknown, types: TypeMap | undefined): { value: unknown; types: TypeMap } {
  if (t.op === "serverTimestamp") return { value: t.result, types: { [t.field]: "timestamp" } };
  if (t.op === "increment") {
    if (t.result !== undefined) return { value: t.result, types: typeof t.result === "string" ? { [t.field]: "double" } : {} };
    const n = typeof cur === "number" ? cur : typeof cur === "string" && types?.[t.field] === "double" ? Number(cur) : 0;
    const sum = n + (t.value as number);
    return Number.isFinite(sum) ? { value: sum, types: {} } : { value: String(sum), types: { [t.field]: "double" } };
  }
  const given = elements(t.value, ["value"], t.types);
  let list = elements(cur, typePath(t.field), types);
  if (t.op === "arrayUnion") {
    for (const e of given) if (!list.some((x) => x.key === e.key)) list.push(e);
  } else {
    list = list.filter((x) => !given.some((e) => e.key === x.key));
  }
  const out: TypeMap = {};
  list.forEach((e, i) => {
    for (const [k, type] of Object.entries(e.types)) out[`${t.field}.${i}${k === "" ? "" : "." + k}`] = type;
  });
  return { value: list.map((e) => e.v), types: out };
}

interface Element {
  v: unknown;
  /** The element's own type map: "" for itself. */
  types: TypeMap;
  /** The same for two elements that are the same value: a time isn't the text that spells it. */
  key: string;
}

function elements(v: unknown, at: string[], types: TypeMap | undefined): Element[] {
  const own: TypeMap[] = Array.isArray(v) ? v.map(() => ({})) : [];
  for (const [k, t] of Object.entries(types ?? {})) {
    const segs = typePath(k);
    if (segs.length <= at.length || at.some((s, i) => s !== segs[i])) continue;
    const rest = segs.slice(at.length + 1);
    const e = own[Number(segs[at.length])];
    if (e) e[rest.length > 0 ? formatTypePath(rest) : ""] = t;
  }
  return own.map((types, i) => {
    const e = (v as unknown[])[i];
    return { v: e, types, key: stable([e, types]) };
  });
}

const formatTypePath = (segs: string[]) => segs.map((s) => (/^[0-9]+$/.test(s) ? s : formatFieldPath([s]))).join(".");

const stable = (v: unknown): string =>
  JSON.stringify(v, (_, x: unknown) => (isMap(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))) : x));
