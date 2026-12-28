// What Flyerbase holds, by collection: the Data API's listings for the
// parity check (docs/data-api.md, "Collections").

import { FlyerbaseError, type Flyerbase } from "@flyerbase/web";

/** Lists one side's collections and missing documents. */
export interface Inventory {
  /** Collection paths under a document, or the root collections, that hold something at any depth. */
  collections(parent?: string): Promise<string[]>;
  /** The ids in collection that have no document but have one somewhere below. */
  missing(collection: string): Promise<string[]>;
}

/** flyerbaseInventory lists with the Data API, which lets workloads do so. */
export function flyerbaseInventory(db: Flyerbase): Inventory {
  return {
    async collections(parent) {
      const q = parent ? `?${new URLSearchParams({ parent })}` : "";
      const { collectionIds } = await db.request<{ collectionIds?: string[] }>("GET", `/v1/collections${q}`);
      return (collectionIds ?? []).map((id) => (parent ? `${parent}/${id}` : id));
    },
    async missing(collection) {
      const out: string[] = [];
      for (;;) {
        const q = new URLSearchParams({ collection, limit: "1000" });
        if (out.length > 0) q.set("after", out[out.length - 1]);
        let page: { documentIds?: string[]; more?: boolean };
        try {
          page = await db.request("GET", `/v1/missing?${q}`);
        } catch (e) {
          if (e instanceof SyntaxError || (e instanceof FlyerbaseError && e.status === 404)) {
            // An unknown route answers in plain text.
            throw new Error("this Flyerbase can't list missing documents (GET /v1/missing): upgrade the data service");
          }
          throw e;
        }
        const ids = page.documentIds ?? [];
        out.push(...ids);
        if (!page.more || ids.length === 0) return out;
      }
    },
  };
}
