// A Firebase bucket and the Storage API, in memory.
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { md5, type GcsMetadata, type GcsWritableBucket, type GcsWritableFile } from "../src/index.js";

/** A Firebase bucket in memory, with generations and metadata revisions. */
export class FakeBucket implements GcsWritableBucket {
  objs = new Map<string, { body: Buffer; meta: GcsMetadata }>();
  clock = Date.UTC(2026, 11, 20, 12);
  /** Runs once, between a read of the metadata and the download. */
  midway?: () => void;
  /** What was written with save, setMetadata and delete. */
  writes: string[] = [];
  /** Runs before a save or a delete; may throw. */
  before?: (what: string, name: string) => void;
  private expect(name: string, at: { ifGenerationMatch: number | string; ifMetagenerationMatch?: number | string }) {
    const m = this.objs.get(name)?.meta;
    const ok = String(at.ifGenerationMatch) === (m?.generation ?? "0") && (at.ifMetagenerationMatch === undefined || String(at.ifMetagenerationMatch) === m?.metageneration);
    if (!ok) throw Object.assign(new Error("conditionNotMet"), { code: 412 });
  }
  private stamp = () => new Date((this.clock += 1)).toISOString();
  write(name: string, text: string, metadata?: Record<string, string>, more: GcsMetadata = {}) {
    const updated = this.stamp();
    const body = Buffer.from(text);
    this.objs.set(name, { body, meta: { bucket: "acme.appspot.com", name, generation: String(this.clock * 1000), metageneration: "1", updated, contentType: "image/png", size: String(body.length), md5Hash: md5(body), metadata, ...more } });
  }
  edit(name: string, change: Partial<GcsMetadata>, sameTime = false) {
    const o = this.objs.get(name)!;
    o.meta = { ...o.meta, ...change, metageneration: String(Number(o.meta.metageneration) + 1), updated: sameTime ? o.meta.updated : this.stamp() };
  }
  file(name: string, opts: { generation?: string | number } = {}): GcsWritableFile {
    const get = () => {
      const o = this.objs.get(name);
      if (!o || (opts.generation !== undefined && String(opts.generation) !== o.meta.generation)) throw Object.assign(new Error("No such object"), { code: 404 });
      return o;
    };
    return {
      getMetadata: async (): Promise<[GcsMetadata]> => {
        const m = structuredClone(get().meta);
        const f = this.midway;
        this.midway = undefined;
        f?.();
        return [m];
      },
      download: async (): Promise<[Buffer]> => [Buffer.from(get().body)],
      save: async (body: Buffer, o: Parameters<GcsWritableFile["save"]>[1]) => {
        this.before?.("save", name);
        this.expect(name, o.preconditionOpts);
        this.writes.push(`save ${name}`);
        this.write(name, body.toString(), { ...o.metadata.metadata }, { contentType: o.metadata.contentType });
      },
      setMetadata: async (m: Parameters<GcsWritableFile["setMetadata"]>[0], at: Parameters<GcsWritableFile["setMetadata"]>[1]) => {
        this.expect(name, at);
        this.writes.push(`metadata ${name}`);
        const metadata = { ...get().meta.metadata, ...m.metadata };
        for (const k of Object.keys(metadata)) if (metadata[k] === null) delete metadata[k];
        this.edit(name, { ...(m.contentType ? { contentType: m.contentType } : {}), metadata });
      },
      delete: async (at: { ifGenerationMatch: number | string }) => {
        this.before?.("delete", name);
        this.expect(name, at);
        this.writes.push(`delete ${name}`);
        this.objs.delete(name);
      },
    };
  }
  async getFiles(q: { prefix?: string; pageToken?: string }): Promise<[{ name: string; metadata: GcsMetadata }[], { pageToken?: string } | null]> {
    const names = [...this.objs.keys()].filter((n) => n.startsWith(q.prefix ?? "")).sort();
    const from = q.pageToken ? names.indexOf(q.pageToken) : 0;
    const files = names.slice(from, from + 2).map((name) => ({ name, metadata: this.objs.get(name)!.meta }));
    return [files, from + 2 < names.length ? { pageToken: names[from + 2] } : null];
  }
}

/** The Storage API in memory: upload, signed download, delete and listing. */
export async function fakeStorageAPI() {
  const objs = new Map<string, { body: Buffer; type: string }>();
  const calls: string[] = [];
  const srv = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const u = new URL(req.url!, "http://x");
      const json = (status: number, v: unknown) => res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(v));
      if (u.pathname.startsWith("/signed/")) {
        const o = objs.get(decodeURIComponent(u.pathname.slice("/signed/".length)));
        return o && !req.headers.authorization ? res.writeHead(200, { "content-type": o.type }).end(o.body) : res.writeHead(o ? 400 : 404).end();
      }
      if (req.headers.authorization !== "Bearer bridge-token") return json(401, {});
      const m = /^\/v1\/buckets\/([^/]+)\/objects(?:\/(.+))?$/.exec(u.pathname)!;
      const bucket = decodeURIComponent(m[1]);
      if (m[2] === undefined) {
        const folder = u.searchParams.get("folder") ? `${u.searchParams.get("folder")}/` : "";
        const below = [...objs].filter(([k]) => k.startsWith(`${bucket}/${folder}`)).map(([k, o]) => ({ name: k.slice(bucket.length + 1), size: o.body.length, contentType: o.type }));
        const all = [
          ...below.filter((f) => !f.name.slice(folder.length).includes("/")).map((file) => ({ file, folder: "" })),
          ...[...new Set(below.filter((f) => f.name.slice(folder.length).includes("/")).map((f) => folder + f.name.slice(folder.length).split("/")[0]))].map((name) => ({ file: undefined, folder: name })),
        ];
        const from = Number(u.searchParams.get("pageToken") ?? 0);
        const page = all.slice(from, from + 2);
        return json(200, { files: page.flatMap((x) => (x.file ? [x.file] : [])), folders: page.flatMap((x) => (x.folder ? [x.folder] : [])), ...(from + 2 < all.length ? { nextPageToken: String(from + 2) } : {}) });
      }
      const key = `${bucket}/${m[2].split("/").map(decodeURIComponent).join("/")}`;
      calls.push(`${req.method} ${key}`);
      const o = objs.get(key);
      if (req.method === "PUT") {
        const body = Buffer.concat(chunks);
        objs.set(key, { body, type: String(req.headers["content-type"]) });
        return json(201, { md5Hash: md5(body) });
      }
      if (!o) return json(404, { error: "not found" });
      if (req.method === "GET") return json(200, { url: `http://${req.headers.host}/signed/${encodeURIComponent(key)}` });
      objs.delete(key);
      return json(200, {});
    });
  });
  srv.listen(0, "127.0.0.1");
  await new Promise((r) => srv.once("listening", r));
  return { url: `http://127.0.0.1:${(srv.address() as AddressInfo).port}`, objs, calls, close: () => srv.close() };
}
