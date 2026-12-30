// Checks the tokens that Flyerbase's Auth API gives, as the services do
// (internal/authn): ES256, a key of the issuer's JWKS, the issuer, the audience
// and the times.

import { createPublicKey, verify, type JsonWebKey, type KeyObject } from "node:crypto";

/** The token isn't good. The message never has any of it. */
export class BadToken extends Error {}

/** The keys can't be had, so nobody knows whether the token is good. */
export class NoKeys extends Error {}

export interface TokenCheckOptions {
  issuer: string;
  audience: string;
  /** Default: /.well-known/jwks.json under the issuer. */
  jwksUrl?: string;
}

const cacheFor = 5 * 60_000;
/** An unknown key asks for the keys again, but not more often than this. */
const minRefetch = 2_000;
const fetchTimeout = 5_000;
/** What the clocks may differ by, in seconds. */
const leeway = 30;

/** Makes the check: it resolves when the token is good, and else throws BadToken or NoKeys. */
export function tokenCheck({ issuer, audience, jwksUrl }: TokenCheckOptions): (token: string) => Promise<void> {
  const url = new URL(jwksUrl || `${issuer.replace(/\/+$/, "")}/.well-known/jwks.json`);
  let keys: Map<string, KeyObject> | undefined;
  let fetched = 0;
  let inflight: Promise<void> | undefined;

  const refresh = () =>
    (inflight ??= (async () => {
      try {
        const res = await fetch(url, { signal: AbortSignal.timeout(fetchTimeout) });
        if (!res.ok) throw new Error(`status ${res.status}`);
        keys = readKeys(await res.json());
        fetched = performance.now();
      } catch (err) {
        throw new NoKeys(`can't get the keys from ${url.origin}${url.pathname}: ${(err as Error).message}`, { cause: err });
      }
    })().finally(() => (inflight = undefined)));

  const keyOf = async (kid: string): Promise<KeyObject> => {
    const known = keys?.get(kid);
    const age = performance.now() - fetched;
    if (known && age < cacheFor) return known;
    if (!keys || age >= minRefetch) {
      try {
        await refresh();
      } catch (err) {
        if (known) return known; // a known key goes on through an outage
        throw err;
      }
    }
    const key = keys?.get(kid);
    if (!key) throw new BadToken("its key is not one of the issuer's");
    return key;
  };

  return async (token) => {
    const parts = token.split(".");
    if (parts.length !== 3 || parts.some((p) => !/^[A-Za-z0-9_-]+$/.test(p))) throw new BadToken("it is not a signed JWT");
    const header = readPart(parts[0]);
    if (header.alg !== "ES256") throw new BadToken("it is not signed with ES256");
    if (header.crit !== undefined) throw new BadToken("its header asks for something unknown (crit)");
    const key = await keyOf(typeof header.kid === "string" ? header.kid : "");
    const signature = Buffer.from(parts[2], "base64url");
    if (!verify("sha256", Buffer.from(`${parts[0]}.${parts[1]}`), { key, dsaEncoding: "ieee-p1363" }, signature)) throw new BadToken("its signature is wrong");
    const { iss, aud, sub, exp, nbf } = readPart(parts[1]);
    const now = Date.now() / 1000;
    if (iss !== issuer) throw new BadToken("it is from another issuer");
    if (!(Array.isArray(aud) ? aud : [aud]).includes(audience)) throw new BadToken("it is for another audience");
    if (typeof exp !== "number" || now > exp + leeway) throw new BadToken("it has ended");
    if (nbf !== undefined && (typeof nbf !== "number" || now + leeway < nbf)) throw new BadToken("it isn't good yet");
    if (typeof sub !== "string" || !sub) throw new BadToken("it names nobody (sub)");
  };
}

function readPart(part: string): Record<string, unknown> {
  let v: unknown;
  try {
    v = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(Buffer.from(part, "base64url")));
  } catch {
    // Said below: the parser's message quotes the text.
  }
  if (typeof v !== "object" || v === null || Array.isArray(v)) throw new BadToken("it can't be read");
  return v as Record<string, unknown>;
}

function readKeys(set: unknown): Map<string, KeyObject> {
  const list = (set as { keys?: unknown } | null)?.keys;
  if (!Array.isArray(list)) throw new Error("it isn't a JWKS");
  const out = new Map<string, KeyObject>();
  for (const k of list as (JsonWebKey & { kid?: string; use?: string; alg?: string })[]) {
    if (k?.kty !== "EC" || k.crv !== "P-256" || (k.use && k.use !== "sig") || (k.alg && k.alg !== "ES256")) continue;
    try {
      out.set(k.kid ?? "", createPublicKey({ key: { kty: k.kty, crv: k.crv, x: k.x, y: k.y }, format: "jwk" }));
    } catch {
      // One that can't be read is none.
    }
  }
  return out;
}
