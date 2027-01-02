// What a seam's snapshots lead to: the seam's own references, so that a write
// to a document that was read goes to the side that owns its slice.
import { like, typedSnapshot } from "@flyerbase/web";
import type { DocRef, DocSnap, QuerySnap } from "./store.js";

/** The snapshot with another reference, and as that one's converter has it. */
export const withRef = <T>(s: DocSnap<unknown>, ref: DocRef<T>): DocSnap<T> => typedSnapshot(like(s, { ref }), ref) as DocSnap<T>;

export const withRefs = (s: QuerySnap, ref: (path: string) => DocRef): QuerySnap =>
  like(s, {
    docs: s.docs.map((d) => withRef(d, ref(d.path))),
    changes: s.changes.map((c) => ({ ...c, doc: withRef(c.doc, ref(c.doc.path)) })),
  });

/** A path without its last name. */
export const above = (path: string): string => path.slice(0, Math.max(path.lastIndexOf("/"), 0));
