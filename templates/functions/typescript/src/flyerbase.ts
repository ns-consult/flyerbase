// A small Flyerbase client for functions: the Data API with the workload's
// token and the trigger's causality headers, and dry-run deliveries.
// See docs/functions.md#dry-run.
import { readFile } from "node:fs/promises";
import type { CloudEvent } from "cloudevents";

/** Set by the dispatcher on events mirrored to a candidate revision. */
export const DRY_RUN_EXTENSION = "flyerbasedryrun";
/** The type of the event a function answers a dry run with. */
export const DRY_RUN_TYPE = "dev.flyerbase.function.v1.dryrun";

/** Whether event is a mirrored delivery whose writes must be recorded, not made. */
export function isDryRun(event: CloudEvent<unknown>): boolean {
  const v = String(event[DRY_RUN_EXTENSION] ?? "").toLowerCase();
  return v === "true" || v === "1";
}

/** A document as the Data API returns it. */
export interface Doc<T = Record<string, unknown>> {
  path: string;
  data: T;
  version: number;
  /** Names the values in data that are not plain JSON, such as {createdAt: "timestamp"}. Give them to set to keep them. */
  types?: Record<string, string>;
}

/** A write a dry run recorded instead of sending. */
export interface Write {
  method: "PUT" | "PATCH" | "DELETE";
  path: string;
  updateMask?: string;
  body?: unknown;
  /** Names the values in body that are not plain JSON. */
  types?: Record<string, string>;
}

/** A call to another service that a dry run recorded. See Data.outside. */
export interface Call {
  method: string;
  address: string;
  body?: Record<string, unknown>;
}

/** An error response from a Flyerbase API. */
export class HTTPError extends Error {
  constructor(readonly status: number, message: string) {
    super(message);
  }
}

/** Supplies the bearer token for each call. */
export type TokenSource = () => Promise<string>;

/**
 * The workload's token: a Kubernetes service account token exchanged at
 * the Auth API (RFC 8693), cached until a minute before it expires.
 */
export function workloadToken(authURL: string, saTokenFile: string, f: typeof fetch = fetch): TokenSource {
  let token = "";
  let expires = 0;
  return async () => {
    if (token && Date.now() < expires) return token;
    const subject = (await readFile(saTokenFile, "utf8")).trim();
    const res = await f(`${authURL}/v1/token`, {
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({
        grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
        subject_token: subject,
        subject_token_type: "urn:ietf:params:oauth:token-type:jwt",
      }),
    });
    if (!res.ok) throw new HTTPError(res.status, `token exchange: ${await res.text()}`);
    const body = (await res.json()) as { access_token: string; expires_in?: number };
    token = body.access_token;
    expires = Date.now() + Math.max(0, (body.expires_in ?? 300) - 60) * 1000;
    return token;
  };
}

/**
 * The causality headers for a write made in reaction to event: same
 * correlation id, the event as cause, its hops, taint and approval. The
 * Data API refuses the write if they don't fit the chain.
 */
export function causeOf(event: CloudEvent<unknown>): Record<string, string> {
  const h: Record<string, string> = {};
  const set = (k: string, v: unknown) => {
    if (v !== undefined && v !== null && v !== "") h[k] = String(v);
  };
  set("Ce-Correlationid", event.correlationid ?? event.id);
  set("Ce-Causationid", event.id);
  set("Ce-Hops", event.hops ?? 0);
  set("Ce-Taint", event.taint);
  set("Ce-Approvalid", event.approvalid);
  return h;
}

/** types as a part of a Write, left out when there are none. */
const some = (types?: Record<string, string>) => (types && Object.keys(types).length > 0 ? { types } : {});

/** The Data API at baseURL. Call forEvent once per delivery. */
export class DataAPI {
  constructor(readonly baseURL: string, readonly token: TokenSource, readonly f: typeof fetch = fetch) {}

  /**
   * From FLYERBASE_DATA_URL and either a fixed FLYERBASE_TOKEN (local runs)
   * or the projected service account token exchanged at FLYERBASE_AUTH_URL.
   * Undefined without a Data API URL.
   */
  static fromEnv(env = process.env): DataAPI | undefined {
    const base = env.FLYERBASE_DATA_URL?.replace(/\/+$/, "");
    if (!base) return undefined;
    const fixed = env.FLYERBASE_TOKEN;
    const token = fixed
      ? async () => fixed
      : workloadToken(env.FLYERBASE_AUTH_URL?.replace(/\/+$/, "") ?? "",
        env.FLYERBASE_SA_TOKEN_FILE ?? "/var/run/secrets/flyerbase/token");
    return new DataAPI(base, token);
  }

  /** The client for one delivery of event. */
  forEvent(event: CloudEvent<unknown>): Data {
    return new Data(this, causeOf(event), isDryRun(event));
  }
}

/**
 * The Data API as seen from one delivery: writes carry the event as their
 * cause, and in a dry run they are recorded instead of sent.
 */
export class Data {
  readonly writes: Write[] = [];
  readonly calls: Call[] = [];

  constructor(readonly api: DataAPI | undefined, readonly cause: Record<string, string>, readonly dryRun: boolean) {}

  /** Reads a document; null when there is none. */
  async get<T = Record<string, unknown>>(path: string): Promise<Doc<T> | null> {
    const res = await this.call("GET", `/v1/documents/${path}`);
    if (res.status === 404) return null;
    return (await res.json()) as Doc<T>;
  }

  /**
   * Replaces or creates the document at path. types names the values that are
   * not plain JSON, as a Doc's types do; without it a time becomes a plain text.
   */
  set(path: string, fields: Record<string, unknown>, types?: Record<string, string>): Promise<void> {
    return this.write({ method: "PUT", path, body: fields, ...some(types) });
  }

  /** Sets the given fields of the document at path and leaves the rest. types is as in set, for the given fields only. */
  update(path: string, fields: Record<string, unknown>, types?: Record<string, string>): Promise<void> {
    return this.write({ method: "PATCH", path, updateMask: Object.keys(fields).sort().join(","), body: fields, ...some(types) });
  }

  /** Deletes the document at path. */
  delete(path: string): Promise<void> {
    return this.write({ method: "DELETE", path });
  }

  /**
   * For a call that changes something in another service, such as a payment. In
   * a dry run it records the call and returns true: skip it then. Otherwise it
   * does nothing and returns false. A rollout and a replay compare what was
   * recorded, so put in body all that matters, such as the amount, and leave
   * secrets out of both.
   */
  outside(method: string, address: string, body?: Record<string, unknown>): boolean {
    if (this.dryRun) this.calls.push({ method, address, body });
    return this.dryRun;
  }

  private async write(w: Write): Promise<void> {
    if (this.dryRun) {
      this.writes.push(w);
      return;
    }
    const mask = w.updateMask ? `?updateMask=${encodeURIComponent(w.updateMask)}` : "";
    // Only a batch takes the types of values, so a write that has some goes as a batch of one.
    const res = w.types
      ? await this.call("POST", "/v1/batch", {
          writes: [{
            path: w.path, data: w.body, types: w.types,
            ...(w.method === "PATCH" ? { op: "update", updateMask: w.updateMask?.split(",") } : { op: "set" }),
          }],
        })
      : await this.call(w.method, `/v1/documents/${w.path}${mask}`, w.body);
    if (res.status === 404) throw new HTTPError(404, `${w.method} ${w.path}: not found`);
  }

  private async call(method: string, path: string, body?: unknown): Promise<Response> {
    if (!this.api) throw new Error("flyerbase: FLYERBASE_DATA_URL is not set");
    const res = await this.api.f(`${this.api.baseURL}${path}`, {
      method,
      headers: {
        ...(method === "GET" ? {} : this.cause),
        authorization: `Bearer ${await this.api.token()}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (!res.ok && res.status !== 404) {
      throw new HTTPError(res.status, `${method} ${path}: ${res.status} ${await res.text()}`);
    }
    return res;
  }
}
