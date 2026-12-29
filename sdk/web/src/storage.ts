// Storage API client for the browser: upload, signed download URLs, folder
// listings and deletion over {url}/v1/buckets/{bucket}/objects.

/** Data accepted by ObjectReference.upload. */
export type UploadData = File | Blob | Uint8Array | ArrayBuffer;

/** Options for ObjectReference.upload. */
export interface UploadOptions {
  /** Overrides the MIME type; defaults to File/Blob.type or application/octet-stream. */
  contentType?: string;
}

/** Metadata returned by upload and delete. */
export interface ObjectInfo {
  name: string;
  size: number;
  contentType: string;
  bucket?: string;
  md5Hash?: string;
  eventId?: string;
  sequence?: number;
  rulesetRevision?: string;
}

/** A temporary signed download URL and its RFC 3339 expiry time. */
export interface SignedURL {
  url: string;
  expiresAt: string;
}

/** Options for BucketReference.list. */
export interface ListOptions {
  /** Maximum number of files and folders to return on one page. */
  pageSize?: number;
  /** Opaque nextPageToken from the previous page. */
  pageToken?: string;
}

/** One file entry returned by BucketReference.list or listAll. */
export interface ListedFile {
  name: string;
  size: number;
  contentType: string;
}

/** One page of files and folders returned by BucketReference.list. */
export interface Listing {
  files: ListedFile[];
  folders: string[];
  nextPageToken?: string;
}

/** @internal What Storage needs from the Flyerbase client. */
export interface StorageTransport {
  url: string;
  fetcher: typeof fetch;
  headers(extra?: Record<string, string>): Promise<Record<string, string>>;
  error(status: number, message: string): Error;
}

function encodeObjectPath(name: string): string {
  return name.split("/").map(encodeURIComponent).join("/");
}

function isEmptyOrSlashOnly(name: string): boolean {
  return name === "" || /^\/+$/.test(name);
}

function checkBucketName(name: string): void {
  if (name === "") {
    throw new Error("bucket name must not be empty");
  }
  if (name === "." || name === "..") {
    throw new Error(`bucket name must not be ${JSON.stringify(name)}`);
  }
}

function checkObjectName(name: string): void {
  if (isEmptyOrSlashOnly(name)) {
    throw new Error("object name must not be empty");
  }
  for (const seg of name.split("/")) {
    if (seg === "." || seg === "..") {
      throw new Error(`object name must not contain ${JSON.stringify(seg)} path segments`);
    }
  }
}

async function sendJSON<T>(
  transport: StorageTransport,
  method: string,
  url: string,
  body?: BodyInit,
  extraHeaders?: Record<string, string>,
): Promise<T> {
  const headers = await transport.headers(extraHeaders);
  const res = await transport.fetcher(url, {
    method,
    headers,
    body,
  });
  const text = await res.text();
  let parsed: unknown;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      // Non-JSON response body (for example text/plain or HTML error pages).
    }
  }
  if (!res.ok) {
    const errObj = parsed && typeof parsed === "object" ? (parsed as { error?: unknown }) : undefined;
    const msg =
      typeof errObj?.error === "string" && errObj.error
        ? errObj.error
        : text.trim() || res.statusText || `HTTP ${res.status}`;
    throw transport.error(res.status, msg);
  }
  if (parsed === undefined) {
    throw transport.error(res.status, "empty response from Storage API");
  }
  return parsed as T;
}

/** A Storage bucket. Files are never cached or queued offline. */
export class BucketReference {
  /** @internal */
  constructor(
    private readonly transport: StorageTransport,
    readonly name: string,
  ) {}

  /** Returns a reference to one object inside this bucket. */
  object(name: string): ObjectReference {
    return new ObjectReference(this.transport, this.name, name);
  }

  /** Lists one page of files and folders directly under folder (default root ""). */
  async list(folder = "", opts: ListOptions = {}): Promise<Listing> {
    checkBucketName(this.name);
    const params = new URLSearchParams();
    params.set("folder", folder);
    if (opts.pageSize !== undefined) {
      params.set("pageSize", String(opts.pageSize));
    }
    if (opts.pageToken !== undefined) {
      params.set("pageToken", opts.pageToken);
    }
    const url = `${this.transport.url}/v1/buckets/${encodeURIComponent(this.name)}/objects?${params.toString()}`;
    const page = await sendJSON<Listing>(this.transport, "GET", url);
    return {
      files: page.files ?? [],
      folders: page.folders ?? [],
      ...(page.nextPageToken ? { nextPageToken: page.nextPageToken } : {}),
    };
  }

  /** Lists every file and folder directly under folder across all pages. */
  async listAll(folder = ""): Promise<{ files: ListedFile[]; folders: string[] }> {
    const files: ListedFile[] = [];
    const folders: string[] = [];
    let pageToken: string | undefined;
    for (;;) {
      const page = await this.list(folder, pageToken === undefined ? undefined : { pageToken });
      files.push(...page.files);
      folders.push(...page.folders);
      if (!page.nextPageToken) {
        return { files, folders };
      }
      pageToken = page.nextPageToken;
    }
  }
}

/** One file in a Storage bucket. Calls never cache offline or retry automatically. */
export class ObjectReference {
  /** @internal */
  constructor(
    private readonly transport: StorageTransport,
    readonly bucket: string,
    readonly name: string,
  ) {}

  private objectUrl(): string {
    checkBucketName(this.bucket);
    checkObjectName(this.name);
    return `${this.transport.url}/v1/buckets/${encodeURIComponent(this.bucket)}/objects/${encodeObjectPath(this.name)}`;
  }

  /** Uploads raw bytes from a File, Blob, Uint8Array, or ArrayBuffer. */
  async upload(data: UploadData, opts: UploadOptions = {}): Promise<ObjectInfo> {
    const url = this.objectUrl();
    const contentType =
      opts.contentType ||
      (typeof Blob !== "undefined" && data instanceof Blob && data.type ? data.type : "application/octet-stream");
    const body: BodyInit = data instanceof Uint8Array ? data.slice() : data;
    return sendJSON<ObjectInfo>(this.transport, "PUT", url, body, { "Content-Type": contentType });
  }

  /** Requests a temporary signed download URL for this object. */
  async url(): Promise<SignedURL> {
    const url = `${this.objectUrl()}?alt=url`;
    return sendJSON<SignedURL>(this.transport, "GET", url);
  }

  /** Deletes this object and returns its metadata. */
  async delete(): Promise<ObjectInfo> {
    const url = this.objectUrl();
    return sendJSON<ObjectInfo>(this.transport, "DELETE", url);
  }
}
