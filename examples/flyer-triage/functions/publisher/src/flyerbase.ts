// A small client for the Data API and the Auth API, enough for a function.
import { readFile } from "node:fs/promises";
import type { CloudEvent } from "cloudevents";

/** Set by the dispatcher on events mirrored to a candidate revision. */
export const DRY_RUN_EXTENSION = "flyerbasedryrun";
/** The type of the event a function answers a dry run with. */
export const DRY_RUN_TYPE = "dev.flyerbase.function.v1.dryrun";

/** Whether event is a mirrored delivery whose side effects must be recorded, not made. */
export function isDryRun(event: CloudEvent<unknown>): boolean {
  const v = String(event[DRY_RUN_EXTENSION] ?? "").toLowerCase();
  return v === "true" || v === "1";
}

/** A write a dry run recorded instead of sending. */
export interface Write {
  method: "PUT" | "PATCH" | "DELETE";
  path: string;
  updateMask?: string;
  body?: unknown;
}

/** A document as the Data API returns it. */
export interface Doc<T = Record<string, unknown>> {
  path: string;
  data: T;
  version: number;
}

/** An error response from the Data API. */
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
 * correlation id, the event as cause, its hops, taint, approval and trace. The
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
  set("traceparent", event.traceparent);
  return h;
}

/** The Data API, called with one token source. */
export class DataAPI {
  constructor(readonly baseURL: string, readonly token: TokenSource, readonly f: typeof fetch = fetch) {}

  async get<T>(path: string, headers: Record<string, string> = {}): Promise<Doc<T> | null> {
    const res = await this.call("GET", path, undefined, headers);
    if (res.status === 404) return null;
    return (await res.json()) as Doc<T>;
  }

  async update(path: string, fields: Record<string, unknown>, headers: Record<string, string> = {}): Promise<void> {
    const mask = Object.keys(fields).join(",");
    await this.call("PATCH", `${path}?updateMask=${mask}`, fields, headers);
  }

  private async call(method: string, path: string, body: unknown, headers: Record<string, string>): Promise<Response> {
    const res = await this.f(`${this.baseURL}/v1/documents/${path}`, {
      method,
      headers: {
        ...headers,
        authorization: `Bearer ${await this.token()}`,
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
