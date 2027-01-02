// Query evaluation in the client, for latency compensation in query
// listeners. A port of internal/query/match.go: same filters, same order
// (type rank, then value; strings by code point; then path), checked
// against it by the shared case table in internal/query/testdata.

import type { Data, WhereOp } from "./index.js";
import type { TypeMap } from "./types.js";

/** A field filter, or an OR or AND of filters. */
export type FilterShape =
  | {
      field: string;
      op: WhereOp;
      value: unknown;
      /** Set by where() for NaN and the infinities, which value then spells as strings. */
      types?: TypeMap;
    }
  | { or: FilterShape[] }
  | { and: FilterShape[] };

/** The field that filters and orders by the document path (Firestore's documentId()). */
export const DOCUMENT_ID = "__name__";

/** The query shape of the Data API. */
export interface QueryShape {
  /** One collection, or */
  collection?: string;
  /** every collection whose last path segment is this id, at any depth. */
  collectionGroup?: string;
  where?: FilterShape[];
  orderBy?: { field: string; direction?: "asc" | "desc" }[];
  limit?: number;
  startAt?: string;
  startAfter?: string;
}

const inequality = new Set<WhereOp>(["<", "<=", ">", ">=", "!=", "not-in"]);

/**
 * The query as the server runs it: fields canonical,
 * document ids as paths, and inequality fields ordered.
 */
export function normalize(q: QueryShape): QueryShape {
  const orderBy = (q.orderBy ?? []).map((o) => ({ field: canonical(o.field), direction: o.direction ?? "asc" }));
  const ineq: string[] = [];
  const toPath = (v: unknown): unknown => {
    if (typeof v !== "string") return v;
    const p = v.replace(/^\/+|\/+$/g, "");
    return p.includes("/") || q.collection === undefined ? p : `${q.collection}/${p}`;
  };
  const norm = (f: FilterShape): FilterShape => {
    if ("or" in f) return { or: f.or.map(norm) };
    if ("and" in f) return { and: f.and.map(norm) };
    const field = canonical(f.field);
    let value = f.value;
    if (field === DOCUMENT_ID) value = Array.isArray(value) ? value.map(toPath) : toPath(value);
    else if (inequality.has(f.op) && !ineq.includes(field)) ineq.push(field);
    return { field, op: f.op, value, ...(f.types && { types: f.types }) };
  };
  const where = q.where?.map(norm);
  // By name, in the direction of the last order, as in Firestore.
  const direction = orderBy.at(-1)?.direction ?? "asc";
  for (const field of ineq.sort(compareFields)) {
    if (!orderBy.some((o) => o.field === field)) orderBy.push({ field, direction });
  }
  return { ...q, ...(where && { where }), orderBy };
}

/** Field paths by their names, segment by segment. */
function compareFields(a: string, b: string): number {
  const [x, y] = [parseFieldPath(a), parseFieldPath(b)];
  for (let i = 0; i < x.length && i < y.length; i++) {
    const c = compareStrings(x[i], y[i]);
    if (c !== 0) return c;
  }
  return x.length - y.length;
}

const fieldOrders = (n: QueryShape) => (n.orderBy ?? []).filter((o) => o.field !== DOCUMENT_ID);
const pathDesc = (n: QueryShape) => {
  const o = n.orderBy ?? [];
  return o.length > 0 && o[o.length - 1].direction === "desc";
};

/** Whether a document path is in the collection or collection group q reads. */
export function inScope(q: QueryShape, path: string): boolean {
  const parent = path.slice(0, Math.max(path.lastIndexOf("/"), 0));
  if (q.collectionGroup !== undefined) return parent.slice(parent.lastIndexOf("/") + 1) === q.collectionGroup;
  return parent === q.collection;
}

/** Whether the document at path satisfies q's filters and has every field q orders by. */
export function matches(q: QueryShape, path: string, data: Data | undefined, types?: TypeMap): boolean {
  if (data === undefined) return false;
  const n = normalize(q);
  for (const o of fieldOrders(n)) if (!lookup(data, o.field).ok) return false;
  return (n.where ?? []).every((f) => matchFilter(f, path, data, types));
}

/**
 * Orders two matching documents as the server does, or undefined when an
 * order value is an array or object, whose order only the database knows.
 */
export function compare(
  q: QueryShape,
  pathA: string,
  a: Data,
  pathB: string,
  b: Data,
  typesA?: TypeMap,
  typesB?: TypeMap,
): number | undefined {
  const n = normalize(q);
  for (const o of fieldOrders(n)) {
    const va = lookup(a, o.field, typesA).value;
    const vb = lookup(b, o.field, typesB).value;
    const ra = rank(va);
    const rb = rank(vb);
    if (ra > 3 || rb > 3) return undefined;
    let c = ra - rb;
    if (c === 0) c = compareScalar(orderKey(va), orderKey(vb));
    if (c !== 0) return Math.sign(o.direction === "desc" ? -c : c);
  }
  const c = compareStrings(pathA, pathB);
  return pathDesc(n) ? -c : c;
}

/** The orders of q turned round, for the last documents of its order. */
export function reversed(q: QueryShape): { field: string; direction: "asc" | "desc" }[] {
  const orders = normalize(q).orderBy ?? [];
  if (orders.length === 0) return [{ field: DOCUMENT_ID, direction: "desc" }];
  return orders.map((o) => ({ field: o.field, direction: o.direction === "desc" ? "asc" : "desc" }));
}

/** The Data API's cursor at a document: its path and its values of the fields that q orders by. */
export function cursorAt(q: QueryShape, path: string, data: Data, types?: TypeMap): string {
  const doubles: number[] = [];
  const values = fieldOrders(normalize(q)).map((o, i) => {
    const { ok, value } = lookup(data, o.field);
    if (!ok) throw new Error(`${path} has no field ${o.field}, which the query orders by`);
    if (types?.[typeKey(parseFieldPath(o.field))] === "double" && typeof value === "string") doubles.push(i);
    return value;
  });
  const bytes = new TextEncoder().encode(JSON.stringify({ v: values, p: path, ...(doubles.length > 0 && { d: doubles }) }));
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

const IDENT = /^[A-Za-z_][A-Za-z0-9_-]*$/;

/**
 * Splits a field path in Firestore's syntax: dotted segments, where a
 * segment that is not an identifier is quoted with backticks and a backtick
 * or backslash in it is escaped with a backslash. A port of query.FieldPath.
 */
export function parseFieldPath(f: string): string[] {
  const bad = (why: string) => new Error(`field ${JSON.stringify(f)}: ${why}`);
  if (f === "") throw bad("empty field path");
  const segs: string[] = [];
  let i = 0;
  for (;;) {
    let seg = "";
    if (f[i] === "`") {
      i++;
      while (i < f.length && f[i] !== "`") {
        if (f[i] === "\\" && ++i === f.length) break;
        seg += f[i++];
      }
      if (i >= f.length) throw bad("unterminated backtick");
      i++;
      if (seg === "") throw bad("empty segment");
    } else {
      let j = f.indexOf(".", i);
      if (j < 0) j = f.length;
      seg = f.slice(i, j);
      i = j;
      if (!IDENT.test(seg)) throw bad("a segment that is not an identifier must be quoted with backticks");
    }
    segs.push(seg);
    if (i === f.length) return segs;
    if (f[i] !== ".") throw bad("expected a dot after a quoted segment");
    if (++i === f.length) throw bad("empty segment");
  }
}

/** Joins segments into a field path, quoting those that need it (query.FormatFieldPath). */
export function formatFieldPath(segs: readonly string[]): string {
  return segs.map((s) => (IDENT.test(s) ? s : "`" + s.replace(/[\\`]/g, (c) => "\\" + c) + "`")).join(".");
}

const canonical = (f: string): string => formatFieldPath(parseFieldPath(f));

/** A type map key: a field path with bare numbers (query.FormatTypePath). */
const typeKey = (segs: readonly string[]): string => segs.map((s) => (/^\d+$/.test(s) ? s : formatFieldPath([s]))).join(".");

const spelled = new Set<unknown>(["NaN", "Infinity", "-Infinity"]);

/**
 * A value as it compares: NaN and the infinities, spelled as strings, are
 * numbers. As in Firestore, NaN orders before every other number, == and !=
 * compare it with itself, and in ranges and in lists it matches nothing.
 */
const typed = (v: unknown, type: string | undefined): unknown => (type === "double" && spelled.has(v) ? Number(v) : v);

function lookup(data: Data, field: string, types?: TypeMap): { ok: boolean; value?: unknown } {
  const segs = parseFieldPath(field);
  let cur: unknown = data;
  for (const seg of segs) {
    if (cur === null || typeof cur !== "object" || Array.isArray(cur) || !(seg in (cur as Data))) return { ok: false };
    cur = (cur as Data)[seg];
  }
  return { ok: true, value: typed(cur, types?.[typeKey(segs)]) };
}

function matchFilter(f: FilterShape, path: string, data: Data, types?: TypeMap): boolean {
  if ("or" in f) return f.or.some((g) => matchFilter(g, path, data, types));
  if ("and" in f) return f.and.every((g) => matchFilter(g, path, data, types));
  const { ok, value: v } =
    f.field === DOCUMENT_ID ? { ok: true, value: path.replace(/^\/+|\/+$/g, "") } : lookup(data, f.field, types);
  const value = typed(f.value, f.types?.value);
  const list = () => asList(f.value).map((x, i) => typed(x, f.types?.[`value.${i}`]));
  const present = ok && v !== null;
  // As in Firestore, a null in a list matches nothing, and in a not-in list
  // it leaves nothing to match.
  const hasNull = () => asList(f.value).includes(null);
  switch (f.op) {
    case "==":
      return ok && jsonEqual(v, value);
    case "!=":
      return present && !jsonEqual(v, value);
    case "<":
    case "<=":
    case ">":
    case ">=": {
      if (!ok || rank(v) !== rank(value) || Number.isNaN(v) || Number.isNaN(value)) return false;
      const c = compareScalar(v, value);
      return f.op === "<" ? c < 0 : f.op === "<=" ? c <= 0 : f.op === ">" ? c > 0 : c >= 0;
    }
    case "in":
      return present && !Number.isNaN(v) && list().some((x) => jsonEqual(x, v));
    case "not-in":
      return present && !hasNull() && (Number.isNaN(v) || !list().some((x) => jsonEqual(x, v)));
    // An array's values compare as JSON holds them, without their types.
    case "array-contains":
      return Array.isArray(v) && !Number.isNaN(value) && v.some((x) => jsonEqual(x, f.value));
    case "array-contains-any":
      return Array.isArray(v) && asList(f.value).some((want, i) => want !== null && !Number.isNaN(list()[i]) && v.some((x) => jsonEqual(x, want)));
  }
  return false;
}

const asList = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);

/** fb_rank: null 0, boolean 1, number 2, string 3, array 4, object 5. */
function rank(v: unknown): number {
  if (v === null || v === undefined) return 0;
  if (typeof v === "boolean") return 1;
  if (typeof v === "number") return 2;
  if (typeof v === "string") return 3;
  if (Array.isArray(v)) return 4;
  return 5;
}

function compareScalar(a: unknown, b: unknown): number {
  if (typeof a === "boolean") return a === b ? 0 : a ? 1 : -1;
  if (typeof a === "string") return compareStrings(a, b as string);
  if (typeof a === "number") {
    // NaN equals itself and comes before every other number.
    const y = b as number;
    if (Number.isNaN(a) || Number.isNaN(y)) return Number(Number.isNaN(y)) - Number(Number.isNaN(a));
    return a < y ? -1 : a > y ? 1 : 0;
  }
  return 0;
}

/** What a value orders by: a string's first 256 characters, as fb_key cuts it. */
function orderKey(v: unknown): unknown {
  if (typeof v !== "string" || v.length <= 256) return v;
  return Array.from(v.slice(0, 512)).slice(0, 256).join("");
}

/** Code point order, which is UTF-8 byte order, as COLLATE "C" compares. */
function compareStrings(a: string, b: string): number {
  const ia = a[Symbol.iterator]();
  const ib = b[Symbol.iterator]();
  for (;;) {
    const x = ia.next();
    const y = ib.next();
    if (x.done || y.done) return x.done && y.done ? 0 : x.done ? -1 : 1;
    const d = x.value.codePointAt(0)! - y.value.codePointAt(0)!;
    if (d !== 0) return Math.sign(d);
  }
}

function jsonEqual(a: unknown, b: unknown): boolean {
  if (rank(a) !== rank(b)) return false;
  if (Array.isArray(a)) {
    const y = b as unknown[];
    return a.length === y.length && a.every((x, i) => jsonEqual(x, y[i]));
  }
  if (a !== null && typeof a === "object") {
    const x = a as Data;
    const y = b as Data;
    const keys = Object.keys(x);
    return keys.length === Object.keys(y).length && keys.every((k) => k in y && jsonEqual(x[k], y[k]));
  }
  return compareScalar(a, b) === 0;
}
