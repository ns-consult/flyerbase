// withConverter(): an app's own objects instead of plain data. It works on
// anything with the methods of the SDK's references and queries, so the
// Firestore adapter and the seams of @flyerbase/web-firestore share it.
import type { Data } from "./index.js";
import type { FieldValue } from "./field-values.js";

/**
 * Turns an app's objects into document data and back, as Firebase's
 * FirestoreDataConverter does; one that is written for it can be passed as it is.
 */
export interface Converter<T> {
  /** options are those of a set() that merges; the object may then be a part of one. */
  toFirestore(model: any, options?: any): Data;
  /** snapshot has the document as it is stored: snapshot.data() gives its fields, snapshot.id its name. */
  fromFirestore(snapshot: any, options?: any): T;
}

type Primitive = string | number | bigint | boolean | symbol | undefined | null;

/** T, where serverTimestamp() and the like may stand for a value. */
export type WithFieldValue<T> = T | (T extends Primitive ? T : T extends object ? { [K in keyof T]: WithFieldValue<T[K]> | FieldValue } : never);

/** A part of T, for a set() that merges. */
export type PartialWithFieldValue<T> = Partial<T> | (T extends Primitive ? T : T extends object ? { [K in keyof T]?: PartialWithFieldValue<T[K]> | FieldValue } : never);

// What is done here is the same for every store, whatever its classes are.
type Any = any;
type Args = Any[];

/** @internal An object like s, of the same class, with some of its properties replaced. */
export function like<T extends object>(s: T, props: Record<string, unknown>): T {
  return Object.create(Object.getPrototypeOf(s) as object, {
    ...Object.getOwnPropertyDescriptors(s),
    ...Object.fromEntries(Object.entries(props).map(([k, value]) => [k, { value, enumerable: true }])),
  }) as T;
}

/** @internal What a write to ref has as data: the object that its converter makes, if it has one. */
export function plainData(ref: object, model: unknown, opts?: { merge?: boolean; mergeFields?: readonly string[] }): Data {
  const c = (ref as { converter?: Converter<unknown> }).converter;
  if (!c) return model as Data;
  return opts?.merge || opts?.mergeFields ? c.toFirestore(model, opts) : c.toFirestore(model);
}

/** @internal The snapshot as ref's converter has it, if it has one. */
export function typedSnapshot<S extends object>(snap: S, ref: object): S {
  const c = (ref as { converter?: Converter<unknown> }).converter;
  if (!c) return snap;
  const s = snap as Any;
  return like(snap, {
    ref,
    plain: snap,
    data: (options?: unknown) => (s.exists ? c.fromFirestore(snap, options) : undefined),
    get: (field: string) => s.get(field) as unknown,
  });
}

/** @internal The snapshot without a converter. */
export const plainSnapshot = <S extends object>(snap: S): S => (snap as { plain?: S }).plain ?? snap;

/** @internal The same document with a converter, or without one for null. */
export function typedDocument<R extends object>(ref: R, converter: Converter<Any> | null): R {
  if (!converter) return ref;
  const r = ref as Any;
  const self: R = like(ref, {
    converter,
    withConverter: (c: Converter<Any> | null) => typedDocument(ref, c),
    get: async (...a: Args) => typedSnapshot((await r.get(...a)) as object, self),
    create: async (model: unknown) => r.create(plainData(self, model)) as unknown,
    set: async (model: unknown, opts?: object) => r.set(plainData(self, model, opts), opts) as unknown,
    onSnapshot: (next: (s: object) => void, ...a: Args) => r.onSnapshot((s: object) => next(typedSnapshot(s, self)), ...a) as unknown,
  });
  return Object.defineProperty(self, "parent", { get: () => typedQuery(r.parent as object, converter) });
}

const steps = ["where", "orderBy", "limit", "limitToLast", "startAt", "startAfter", "endAt", "endBefore"];

/** @internal The same query or collection with a converter, or without one for null. */
export function typedQuery<Q extends object>(query: Q, converter: Converter<Any> | null): Q {
  if (!converter) return query;
  const q = query as Any;
  const doc = (d: Any) => typedSnapshot(d as object, typedDocument(d.ref as object, converter));
  const list = (s: Any) => like(s as object, { docs: s.docs.map(doc), changes: s.changes.map((c: Any) => ({ ...c, doc: doc(c.doc) })) });
  return like(query, {
    converter,
    ...Object.fromEntries(steps.map((m) => [m, (...a: Args) => typedQuery(q[m](...a) as object, converter)])),
    withConverter: (c: Converter<Any> | null) => typedQuery(query, c),
    get: async (...a: Args) => list(await q.get(...a)),
    onSnapshot: (next: (s: object) => void, ...a: Args) => q.onSnapshot((s: object) => next(list(s)), ...a) as unknown,
    ...(typeof q.doc === "function" && { doc: (...a: Args) => typedDocument(q.doc(...a) as object, converter) }),
  });
}
