// Calls of Flyerbase's services that take the place of a Google client library in server code.

import { podToken } from "./token.js";

export interface DataAPIOptions {
  /** Base URL of the service. Without it, FLYERBASE_DATA_URL, or FLYERBASE_STORAGE_URL for files. */
  url?: string;
  /** Gives a token that the rules let do this. Without it, FLYERBASE_TOKEN, or the pod's own is exchanged at FLYERBASE_AUTH_URL. */
  token?: () => Promise<string>;
}

export interface Answer {
  status: number;
  body: { id?: string; duplicate?: boolean; error?: string };
}

/** Posts JSON. Throws only if there is no answer. */
export type Post = (path: string, body: object) => Promise<Answer>;

/** Reads the environment at the first call: a codebase is also loaded where nothing of this is set. what is the name that an error begins with. */
export function dataAPI(what: string, opts: DataAPIOptions): Post {
  let api: { url: string; token: () => Promise<string> } | undefined;
  return async (path, body) => {
    const { url, token } = (api ??= connect(what, opts, "FLYERBASE_DATA_URL", "the Data API"));
    const res = await fetch(url + path, {
      method: "POST",
      headers: { Authorization: `Bearer ${await token()}`, "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(30_000),
    });
    return { status: res.status, body: (await res.json()) as Answer["body"] };
  };
}

/** Something in the environment is missing, so no call was made. */
export class NotSetUp extends Error {}

/** Where a service is, and what gives a token for it. address is the variable that says so. */
export function connect(what: string, opts: DataAPIOptions, address: string, service: string): { url: string; token: () => Promise<string> } {
  const { FLYERBASE_TOKEN: fixed, FLYERBASE_AUTH_URL: auth } = process.env;
  const url = (opts.url ?? process.env[address] ?? "").replace(/\/+$/, "");
  if (!url) throw new NotSetUp(`${what} needs ${address}, the address of ${service}`);
  if (opts.token) return { url, token: opts.token };
  if (fixed) return { url, token: async () => fixed };
  if (!auth) throw new NotSetUp(`${what} needs FLYERBASE_AUTH_URL, the address of the Auth API, to get a token`);
  return { url, token: podToken(auth) };
}
