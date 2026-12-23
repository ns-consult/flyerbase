// Query evaluation in the client, for latency compensation in query
// listeners. A port of internal/query/match.go: same filters, same order
// (type rank, then value; strings by code point; then path), checked
// against it by the shared case table in internal/query/testdata.

import type { Data, WhereOp } from "./index.js";

/** The query shape of the Data API. */
export interface QueryShape {
  /** One collection, or */
  collection?: string;
  /** every collection whose last path segment is this id, at any depth. */
  collectionGroup?: string;
  where?: { field: string; op: WhereOp; value: unknown }[];
  orderBy?: { field: string; direction?: "asc" | "desc" }[];
  limit?: number;
  startAt?: string;
  startAfter?: string;
}

const DEFAULT_LIMIT = 100;
const inequality = new Set<WhereOp>(["<", "<=", ">", ">=", "!=", "not-in"]);

/** The query as the server runs it: default limit, inequality fields ordered. */
export function normalize(q: QueryShape): Required<Pick<QueryShape, "limit">> & QueryShape {
  const orderBy = (q.orderBy ?? []).map((o) => ({ field: canonical(o.field), direction: o.direction ?? "asc" }));
  const where = q.where?.map((f) => ({ ...f, field: canonical(f.field) }));
  for (const f of where ?? []) {
    if (inequality.has(f.op) && !orderBy.some((o) => o.field === f.field)) {
      orderBy.push({ field: f.field, direction: "asc" });
    }
  }
  return { ...q, ...(where && { where }), orderBy, limit: q.limit || DEFAULT_LIMIT };
}

/** Whether a document path is in the collection or collection group q reads. */
export function inScope(q: QueryShape, path: string): boolean {
  const parent = path.slice(0, Math.max(path.lastIndexOf("/"), 0));
  if (q.collectionGroup !== undefined) return parent.slice(parent.lastIndexOf("/") + 1) === q.collectionGroup;
  return parent === q.collection;
}

/** Whether data satisfies q's filters and has every field q orders by. */
export function matches(q: QueryShape, data: Data | undefined): boolean {
  if (data === undefined) return false;
  const n = normalize(q);
  for (const o of n.orderBy ?? []) if (!lookup(data, o.field).ok) return false;
  return (n.where ?? []).every((f) => matchFilter(f, data));
}

/**
 * Orders two matching documents as the server does, or undefined when an
 * order value is an array or object, whose order only the database knows.
 */
export function compare(q: QueryShape, pathA: string, a: Data, pathB: string, b: Data): number | undefined {
  const order = normalize(q).orderBy ?? [];
  for (const o of order) {
    const va = lookup(a, o.field).value;
    const vb = lookup(b, o.field).value;
    const ra = rank(va);
    const rb = rank(vb);
    if (ra > 3 || rb > 3) return undefined;
    let c = ra - rb;
    if (c === 0) c = compareScalar(va, vb);
    if (c !== 0) return Math.sign(o.direction === "desc" ? -c : c);
  }
  const c = compareStrings(pathA, pathB);
  return order.length > 0 && order[order.length - 1].direction === "desc" ? -c : c;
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

function lookup(data: Data, field: string): { ok: boolean; value?: unknown } {
  let cur: unknown = data;
  for (const seg of parseFieldPath(field)) {
    if (cur === null || typeof cur !== "object" || Array.isArray(cur) || !(seg in (cur as Data))) return { ok: false };
    cur = (cur as Data)[seg];
  }
  return { ok: true, value: cur };
}

function matchFilter(f: { field: string; op: WhereOp; value: unknown }, data: Data): boolean {
  const { ok, value: v } = lookup(data, f.field);
  const present = ok && v !== null;
  switch (f.op) {
    case "==":
      return ok && jsonEqual(v, f.value);
    case "!=":
      return present && !jsonEqual(v, f.value);
    case "<":
    case "<=":
    case ">":
    case ">=": {
      if (!ok || rank(v) !== rank(f.value)) return false;
      const c = compareScalar(v, f.value);
      return f.op === "<" ? c < 0 : f.op === "<=" ? c <= 0 : f.op === ">" ? c > 0 : c >= 0;
    }
    case "in":
      return ok && asList(f.value).some((x) => jsonEqual(x, v));
    case "not-in":
      return present && !asList(f.value).some((x) => jsonEqual(x, v));
    case "array-contains":
      return Array.isArray(v) && v.some((x) => jsonEqual(x, f.value));
    case "array-contains-any":
      return Array.isArray(v) && asList(f.value).some((want) => v.some((x) => jsonEqual(x, want)));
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
  if (typeof a === "number") return a < (b as number) ? -1 : a > (b as number) ? 1 : 0;
  return 0;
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
