// The bridge's Flyerbase token when it runs as a Cloud Function: the
// function's Google ID token, exchanged at the Auth API for a workload token.

import { readFile } from "node:fs/promises";

export interface GoogleWorkloadTokenOptions {
  /** Base URL of the Auth API, e.g. https://auth.acme-prod.example. */
  authUrl: string;
  /** Audience the Auth API's Google upstream expects, e.g. flyerbase-auth. */
  audience: string;
  /** fetch to use; defaults to the global one. */
  fetch?: typeof fetch;
  /** Metadata server; defaults to the one every Cloud Function has. */
  metadataUrl?: string;
}

const grant = "urn:ietf:params:oauth:grant-type:token-exchange";
const jwtType = "urn:ietf:params:oauth:token-type:jwt";

/**
 * googleWorkloadToken returns a token source for Flyerbase({token}). It asks
 * the metadata server for an ID token of the function's service account,
 * exchanges it at {authUrl}/v1/token (RFC 8693), and caches the result until
 * a minute before it expires. The Auth API needs https://accounts.google.com
 * as a workload upstream and the service account registered as a workload
 * with the firebase-bridge role.
 */
export function googleWorkloadToken(opts: GoogleWorkloadTokenOptions): () => Promise<string> {
  const f = opts.fetch ?? globalThis.fetch.bind(globalThis);
  const md = opts.metadataUrl ?? "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity";
  return exchangedToken(opts.authUrl, async () => {
    const id = await f(`${md}?audience=${encodeURIComponent(opts.audience)}&format=full`, {
      headers: { "Metadata-Flavor": "Google" },
    });
    if (!id.ok) throw new Error(`metadata server: ${id.status}`);
    return id.text();
  }, f);
}

/** The workload token that the Auth API gives for the one of mine, kept until a minute before it expires. */
export function exchangedToken(authUrl: string, mine: () => Promise<string>, f: typeof fetch = globalThis.fetch.bind(globalThis)): () => Promise<string> {
  const auth = authUrl.replace(/\/+$/, "");
  let cached: { token: string; until: number } | undefined;
  let inflight: Promise<string> | undefined;
  const fetchToken = async (): Promise<string> => {
    const subject = (await mine()).trim();
    const res = await f(`${auth}/v1/token`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ grant_type: grant, subject_token: subject, subject_token_type: jwtType }).toString(),
    });
    const body = (await res.json().catch(() => ({}))) as { access_token?: string; expires_in?: number; error_description?: string };
    if (!res.ok || !body.access_token) throw new Error(`auth api: ${res.status} ${body.error_description ?? ""}`.trim());
    cached = { token: body.access_token, until: Date.now() + Math.max(0, (body.expires_in ?? 300) - 60) * 1000 };
    return body.access_token;
  };
  return async () => {
    if (cached && Date.now() < cached.until) return cached.token;
    inflight ??= fetchToken().finally(() => (inflight = undefined));
    return inflight;
  };
}

/** What the bridge's programs sign in with: FLYERBASE_TOKEN as it is, or else the Google identity of the machine that they run on. */
export function bridgeToken(env: NodeJS.ProcessEnv = process.env): () => Promise<string> {
  const fixed = env.FLYERBASE_TOKEN;
  if (fixed) return async () => fixed;
  if (!env.FLYERBASE_AUTH_URL) throw new Error("FLYERBASE_AUTH_URL is required, or FLYERBASE_TOKEN");
  return googleWorkloadToken({ authUrl: env.FLYERBASE_AUTH_URL, audience: env.FLYERBASE_AUDIENCE ?? "flyerbase-auth" });
}

/** The workload token of the function or pod that this runs in, from the service account token that a Function has. */
export function podToken(authUrl: string): () => Promise<string> {
  const file = process.env.FLYERBASE_SA_TOKEN_FILE ?? "/var/run/secrets/flyerbase/token";
  return exchangedToken(authUrl, () => readFile(file, "utf8"));
}
