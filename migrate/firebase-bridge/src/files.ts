// Server code that reads and writes files, with the names of firebase-admin/storage
// and @google-cloud/storage, over Flyerbase's Storage API (docs/storage.md). Import
// it from "@flyerbase/firebase-bridge/storage". What the Storage API can't keep,
// such as custom metadata, is an error: it must never look done.

import { createWriteStream } from "node:fs";
import { readFile } from "node:fs/promises";
import { basename, extname } from "node:path";
import { Readable, Writable } from "node:stream";
import { pipeline } from "node:stream/promises";
import type { ReadableStream } from "node:stream/web";
import { FlyerbaseError } from "@flyerbase/web";
import { connect, type DataAPIOptions } from "./data-api.js";
import { StorageClient } from "./storage.js";

/** Why a call failed. */
export class StorageError extends Error {
  constructor(
    /** The status, as in Cloud Storage's errors: 404 for a file that isn't there. */
    readonly code: number,
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options);
    this.name = "StorageError";
  }
}

export interface StorageOptions extends DataAPIOptions {
  /** Flyerbase's bucket for the name that the code has. Without it, FLYERBASE_BUCKETS: acme.appspot.com=uploads,... */
  buckets?: Record<string, string>;
}

export interface SaveOptions {
  /** Without it, what the end of the name says. */
  contentType?: string;
  metadata?: { contentType?: string };
  /** ifGenerationMatch: 0 makes only a new file. */
  preconditionOpts?: { ifGenerationMatch?: 0 };
  /** These do nothing: an upload is one request, and its bytes are always checked. */
  resumable?: boolean;
  validation?: string | boolean;
  timeout?: number;
}

export interface FileMetadata {
  name: string;
  bucket: string;
  size: number;
  contentType: string;
  md5Hash?: string;
  updated?: string;
}

export type FileData = string | Uint8Array | AsyncIterable<string | Uint8Array>;

const types: Record<string, string> = {
  ".avif": "image/avif", ".css": "text/css", ".csv": "text/csv", ".gif": "image/gif", ".heic": "image/heic", ".html": "text/html", ".jpeg": "image/jpeg", ".jpg": "image/jpeg",
  ".js": "text/javascript", ".json": "application/json", ".m4a": "audio/mp4", ".md": "text/markdown", ".mov": "video/quicktime", ".mp3": "audio/mpeg", ".mp4": "video/mp4",
  ".pdf": "application/pdf", ".png": "image/png", ".svg": "image/svg+xml", ".txt": "text/plain", ".wav": "audio/wav", ".webm": "video/webm", ".webp": "image/webp",
  ".xml": "application/xml", ".zip": "application/zip",
};

const noFile = (name: string) => new StorageError(404, `there is no file ${name}`);

/** What the Storage API answered, as an error with a code. */
async function asked<T>(call: Promise<T>): Promise<T> {
  try {
    return await call;
  } catch (err) {
    throw err instanceof FlyerbaseError ? new StorageError(err.status, err.message, { cause: err }) : err;
  }
}

/** Refuses what would get lost. */
function only(call: string, options: object | undefined, names: string[]): void {
  for (const [name, value] of Object.entries(options ?? {})) {
    if (value !== undefined && !names.includes(name)) throw new StorageError(400, `${call}: Flyerbase's Storage API has no ${name}`);
  }
}

/** Checks the options of an upload, and answers the type of the file. */
function uploadType(call: string, name: string, options: SaveOptions): string | undefined {
  only(call, options, ["contentType", "metadata", "preconditionOpts", "resumable", "validation", "timeout"]);
  only(`${call}, metadata`, options.metadata, ["contentType"]);
  const { ifGenerationMatch, ...others } = options.preconditionOpts ?? {};
  only(`${call}, preconditionOpts`, others, []);
  if (ifGenerationMatch !== undefined && ifGenerationMatch !== 0) throw new StorageError(400, `${call}: ifGenerationMatch can only be 0, for a new file`);
  return options.contentType ?? options.metadata?.contentType ?? types[extname(name).toLowerCase()];
}

async function bytes(data: FileData): Promise<Buffer> {
  if (typeof data === "string") return Buffer.from(data);
  if (data instanceof Uint8Array) return Buffer.from(data);
  const all: Uint8Array[] = [];
  for await (const part of data) all.push(Buffer.from(part as Uint8Array));
  return Buffer.concat(all);
}

/** A file, whether it is there or not. */
export class StorageFile {
  /** What getFiles and getMetadata found. */
  metadata: Partial<FileMetadata> = {};

  constructor(
    readonly bucket: Bucket,
    readonly name: string,
  ) {}

  /** The bytes, or none if they went to destination. start and end count from 0, and the byte at end is among them. */
  async download(options: { destination?: string; start?: number; end?: number; validation?: string | boolean } = {}): Promise<[Buffer]> {
    only("download", options, ["destination", "start", "end", "validation"]);
    const { destination, start, end } = options;
    if (destination !== undefined) {
      await pipeline(this.createReadStream({ start, end }), createWriteStream(destination));
      return [Buffer.alloc(0)];
    }
    return [await bytes(this.createReadStream({ start, end }) as AsyncIterable<Uint8Array>)];
  }

  createReadStream(options: { start?: number; end?: number; validation?: string | boolean } = {}): Readable {
    only("createReadStream", options, ["start", "end", "validation"]);
    const { start = 0, end } = options;
    const range = start === 0 && end === undefined ? undefined : `bytes=${start}-${end ?? ""}`;
    const open = async function* (file: StorageFile) {
      const res = await asked(file.bucket.client().open(file.bucket.name, file.name, range));
      if (!res) throw noFile(file.name);
      if (res.body) yield* res.body as ReadableStream<Uint8Array>;
    };
    return Readable.from(open(this), { objectMode: false });
  }

  async save(data: FileData, options: SaveOptions = {}): Promise<void> {
    const type = uploadType("save", this.name, options);
    await asked(this.bucket.client().put(this.bucket.name, this.name, await bytes(data), type, options.preconditionOpts?.ifGenerationMatch === 0));
  }

  /** Keeps what is written in memory, and uploads it at the end. finish comes once the file is there. */
  createWriteStream(options: SaveOptions = {}): Writable {
    uploadType("createWriteStream", this.name, options);
    const all: Buffer[] = [];
    return new Writable({
      write: (part: Buffer, _encoding, done) => {
        all.push(part);
        done();
      },
      final: (done) => void this.save(Buffer.concat(all), options).then(() => done(), done),
    });
  }

  async delete(options: { ignoreNotFound?: boolean } = {}): Promise<void> {
    only("delete", options, ["ignoreNotFound"]);
    if (!(await asked(this.bucket.client().delete(this.bucket.name, this.name))) && !options.ignoreNotFound) throw noFile(this.name);
  }

  async exists(): Promise<[boolean]> {
    return [(await asked(this.bucket.client().signed(this.bucket.name, this.name))) !== undefined];
  }

  async getMetadata(): Promise<[FileMetadata]> {
    const res = await asked(this.bucket.client().open(this.bucket.name, this.name));
    if (!res) throw noFile(this.name);
    await res.body?.cancel();
    const md5 = /^"([0-9a-f]{32})"$/.exec(res.headers.get("etag") ?? "")?.[1];
    const updated = res.headers.get("last-modified");
    const found: FileMetadata = {
      name: this.name,
      bucket: this.bucket.name,
      size: Number(res.headers.get("content-length") ?? 0),
      contentType: res.headers.get("content-type") ?? "application/octet-stream",
      ...(md5 ? { md5Hash: Buffer.from(md5, "hex").toString("base64") } : {}),
      ...(updated ? { updated: new Date(updated).toISOString() } : {}),
    };
    this.metadata = found;
    return [found];
  }

  /** To a name in the same bucket, or to a file of any bucket. */
  async copy(destination: string | StorageFile): Promise<[StorageFile]> {
    return [await this.#give(destination, false)];
  }

  async move(destination: string | StorageFile): Promise<[StorageFile]> {
    return [await this.#give(destination, true)];
  }

  rename(destination: string | StorageFile): Promise<[StorageFile]> {
    return this.move(destination);
  }

  async #give(destination: string | StorageFile, move: boolean): Promise<StorageFile> {
    const to = typeof destination === "string" ? this.bucket.file(destination) : destination;
    const client = this.bucket.client();
    if (to.bucket.name === this.bucket.name) {
      if (!(await asked(client.copy(this.bucket.name, this.name, to.name, move)))) throw noFile(this.name);
      return to;
    }
    const file = await asked(client.get(this.bucket.name, this.name));
    if (!file) throw noFile(this.name);
    await asked(client.put(to.bucket.name, to.name, file.body, file.contentType));
    if (move) await this.delete();
    return to;
  }

  /** An address to read the file without signing in. It lasts as long as the Storage API gives it, 15 minutes by default. */
  async getSignedUrl(options: { action: "read"; expires: string | number | Date; version?: "v2" | "v4" }): Promise<[string]> {
    only("getSignedUrl", options, ["action", "expires", "version"]);
    if (options.action !== "read") throw new StorageError(400, "getSignedUrl: an address on Flyerbase is only for reading");
    const at = await asked(this.bucket.client().signed(this.bucket.name, this.name));
    if (!at) throw noFile(this.name);
    const wanted = new Date(options.expires).getTime();
    // The answer has whole seconds.
    if (!(wanted <= Date.parse(at.expiresAt) + 1000)) throw new StorageError(400, `getSignedUrl: the address would end at ${at.expiresAt}, before expires. The Storage API's -url-ttl says how long they last`);
    return [at.url];
  }
}

export class Bucket {
  constructor(
    /** The bucket's name on Flyerbase. */
    readonly name: string,
    /** @internal */
    readonly client: () => StorageClient,
  ) {}

  file(name: string): StorageFile {
    return new StorageFile(this, name);
  }

  /** Uploads a file from the disk. */
  async upload(path: string, options: SaveOptions & { destination?: string | StorageFile } = {}): Promise<[StorageFile]> {
    const { destination = basename(path), ...rest } = options;
    const file = typeof destination === "string" ? this.file(destination) : destination;
    // The name on the disk says what it is if the new one doesn't.
    const contentType = uploadType("upload", file.name, rest) ?? uploadType("upload", path, rest);
    await file.save(await readFile(path), { ...rest, contentType });
    return [file];
  }

  /** Every file whose name begins with prefix, in the order of their names. */
  async getFiles(options: { prefix?: string; autoPaginate?: true } = {}): Promise<[StorageFile[]]> {
    only("getFiles", options, ["prefix", "autoPaginate"]);
    if (options.autoPaginate === (false as boolean)) throw new StorageError(400, "getFiles: it always answers all files");
    const files: StorageFile[] = [];
    const all = async () => {
      for await (const { name, size, contentType } of this.client().withPrefix(this.name, options.prefix ?? "")) {
        const file = this.file(name);
        file.metadata = { name, bucket: this.name, size, contentType };
        files.push(file);
      }
    };
    await asked(all());
    return [files.sort((a, b) => (a.name < b.name ? -1 : 1))];
  }

  /** Deletes every file whose name begins with prefix, one after the other. */
  async deleteFiles(options: { prefix: string }): Promise<void> {
    only("deleteFiles", options, ["prefix"]);
    if (!options?.prefix) throw new StorageError(400, "deleteFiles: say a prefix, or every file in the bucket would go");
    for (const file of (await this.getFiles(options))[0]) await file.delete({ ignoreNotFound: true });
  }
}

/** The Storage of firebase-admin/storage, for Flyerbase's buckets. */
export class Storage {
  #client: StorageClient | undefined;

  constructor(private readonly options: StorageOptions = {}) {}

  /** The bucket that Flyerbase has for this name, or for the app's default one. */
  bucket(name?: string): Bucket {
    const buckets = this.options.buckets ?? fromEnvironment();
    const asks = (name ?? defaultBucket(buckets)).replace(/^gs:\/\/|\/+$/g, "");
    // An event names Flyerbase's bucket, and the code may name Firebase's.
    const other = Object.keys(buckets).find((from) => from !== asks && buckets[from] === asks);
    if (other && (buckets[asks] ?? asks) !== asks) throw new StorageError(400, `the bucket ${asks}: on Flyerbase it is ${buckets[asks]}, but there is also the one that ${other} is. Give one of them another name on Flyerbase`);
    const own = Object.hasOwn(buckets, asks) ? buckets[asks] : asks;
    if (!/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(own)) throw new StorageError(400, `the bucket ${asks}: say which one it is on Flyerbase, with FLYERBASE_BUCKETS=${asks}=NAME`);
    return new Bucket(own, () => (this.#client ??= new StorageClient(connect("getStorage", this.options, "FLYERBASE_STORAGE_URL", "the Storage API"))));
  }
}

function fromEnvironment(): Record<string, string> {
  return Object.fromEntries((process.env.FLYERBASE_BUCKETS ?? "").split(",").filter(Boolean).map((pair) => pair.split("=", 2) as [string, string]));
}

function defaultBucket(buckets: Record<string, string>): string {
  let name: string | undefined;
  try {
    name = (JSON.parse(process.env.FIREBASE_CONFIG ?? "{}") as { storageBucket?: string }).storageBucket;
  } catch {
    // The name of a file with the config. Code that counts on it can name the bucket.
  }
  const all = Object.keys(buckets);
  name ??= all.length === 1 ? all[0] : undefined;
  if (!name) throw new StorageError(400, "there is no default bucket: name one, or set storageBucket in FIREBASE_CONFIG");
  return name;
}

let own: Storage | undefined;

/**
 * Reads and writes files as the function or the pod that it runs in. An app of
 * firebase-admin may be given, as in Firebase's getStorage(app), and makes no
 * difference.
 */
export function getStorage(_app?: unknown): Storage {
  return (own ??= new Storage());
}
