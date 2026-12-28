import type { ParitySource, SourceDoc } from "../src/index.js";

/** An in-memory Firestore: documents by path, each with data and a commit time. */
export class FakeSource implements ParitySource {
  docs = new Map<string, SourceDoc>();
  reads = 0;
  failAfterPages = Infinity;
  put(path: string, data: Record<string, unknown>, second: number) {
    this.docs.set(path, { path, data, updateTime: `2026-12-20T10:00:${String(second).padStart(2, "0")}.000001Z` });
  }
  async get(path: string) {
    return this.docs.get(path);
  }
  async collections(parent?: string) {
    const depth = parent ? parent.split("/").length + 1 : 1;
    const out = new Set<string>();
    for (const p of this.docs.keys()) {
      const segs = p.split("/");
      if (segs.length <= depth) continue;
      const c = segs.slice(0, depth).join("/");
      if (!parent || c.startsWith(parent + "/")) out.add(c);
    }
    return [...out].sort();
  }
  /** Existing documents, and those that only have something below them. */
  async ids(collection: string) {
    const below = [...this.docs.keys()].filter((p) => p.startsWith(collection + "/"));
    return [...new Set(below.map((p) => p.slice(collection.length + 1).split("/")[0]))].sort();
  }
  async page(collection: string, afterId: string | undefined, limit: number) {
    if (this.reads++ >= this.failAfterPages) throw new Error("source went away");
    const depth = collection.split("/").length + 1;
    return [...this.docs.values()]
      .filter((d) => d.path.startsWith(collection + "/") && d.path.split("/").length === depth)
      .sort((a, b) => (a.path < b.path ? -1 : 1))
      .filter((d) => afterId === undefined || d.path.slice(collection.length + 1) > afterId)
      .slice(0, limit);
  }
}

