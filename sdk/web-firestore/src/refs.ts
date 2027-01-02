// What a seam's snapshots lead to: the seam's own references, so that a write
// to a document that was read goes to the side that owns its slice.
import type { DocRef, DocSnap, QuerySnap } from "./store.js";

/** A snapshot like s, of the same class, with some of its properties replaced. */
export function like<T extends object>(s: T, props: Partial<T>): T {
  return Object.create(Object.getPrototypeOf(s) as object, {
    ...Object.getOwnPropertyDescriptors(s),
    ...Object.fromEntries(Object.entries(props).map(([k, value]) => [k, { value: value as unknown, enumerable: true }])),
  }) as T;
}

export const withRef = (s: DocSnap, ref: DocRef): DocSnap => like(s, { ref });

export const withRefs = (s: QuerySnap, ref: (path: string) => DocRef): QuerySnap =>
  like(s, {
    docs: s.docs.map((d) => withRef(d, ref(d.path))),
    changes: s.changes.map((c) => ({ ...c, doc: withRef(c.doc, ref(c.doc.path)) })),
  });

/** A path without its last name. */
export const above = (path: string): string => path.slice(0, Math.max(path.lastIndexOf("/"), 0));
