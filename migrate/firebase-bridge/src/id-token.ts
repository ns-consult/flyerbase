// Checks tokens as the services do (internal/authn): the signature with a key of
// the issuer's JWKS, the issuer, the audience and the times. Those are the tokens
// of Flyerbase's Auth API, and for an app that keeps them, Firebase's ID tokens
// and App Check tokens.

import { createPublicKey, verify, type JsonWebKey, type KeyObject } from "node:crypto";

/** The token isn't good. The message never has any of it. */
export class BadToken extends Error {
  constructor(message: string, /** It was good once. */ readonly ended = false) {
    super(message);
  }
}

/** The keys can't be had, so nobody knows whether the token is good. */
export class NoKeys extends Error {}

export interface TokenCheckOptions {
  issuer: string;
  audience: string;
  /** Default: /.well-known/jwks.json under the issuer. */
  jwksUrl?: string;
  /** Default: ES256. */
  alg?: "ES256" | "RS256";
  /** How long keys are good, in milliseconds. Default: 5 minutes. */
  cacheFor?: number;
  /** Looks at what else the token says, and throws BadToken. */
  claims?: (claims: Record<string, unknown>, now: number) => void;
}

/** Google gives out its next keys ahead of their use, and an unknown one asks again at once. */
const googleCacheFor = 60 * 60_000;
/** An unknown key asks for the keys again, but not more often than this. */
const minRefetch = 2_000;
const fetchTimeout = 5_000;
/** What the clocks may differ by, in seconds. */
const leeway = 30;

/** The check of the ID tokens that Firebase Authentication gives for a project, by its id. */
export function firebaseTokenCheck(project: string, jwksUrl?: string) {
  return tokenCheck({
    issuer: `https://securetoken.google.com/${project}`, audience: project, alg: "RS256", cacheFor: googleCacheFor,
    jwksUrl: jwksUrl || "https://www.googleapis.com/service_accounts/v1/jwk/securetoken@system.gserviceaccount.com",
    claims: ({ sub, iat, auth_time, firebase }, now) => {
      if ((sub as string).length > 128) throw new BadToken("its sub is longer than 128 characters");
      if (typeof iat !== "number" || iat > now + leeway) throw new BadToken("its iat is in the future");
      if (typeof auth_time !== "number" || auth_time > now + leeway) throw new BadToken("its auth_time is in the future");
      // Somebody of a tenant can have the uid of another person of the project.
      if ((firebase as { tenant?: unknown } | undefined)?.tenant) throw new BadToken("it is of somebody in an Identity Platform tenant");
    },
  });
}

/** The check of a Firebase project's App Check tokens, by its number. */
export function appCheckTokenCheck(projectNumber: string, jwksUrl?: string) {
  return tokenCheck({
    issuer: `https://firebaseappcheck.googleapis.com/${projectNumber}`, audience: `projects/${projectNumber}`, alg: "RS256", cacheFor: googleCacheFor,
    jwksUrl: jwksUrl || "https://firebaseappcheck.googleapis.com/v1/jwks",
  });
}

/** Resolves to what the token says when it is good, and else throws BadToken or NoKeys. */
export type Check = (token: string) => Promise<Record<string, unknown>>;

/** Makes a check. What fails is the address in the variable. */
export function checkAt(variable: string, make: () => Check): Check {
  try {
    return make();
  } catch {
    throw new Error(`${variable} is not an address`);
  }
}

/**
 * The check of a caller's token: one of Flyerbase's, or of the Firebase project
 * if there is one. Throws an error that says what is missing in the environment,
 * after the words in needs.
 */
export function callerCheck(env: NodeJS.ProcessEnv, needs: string): Check {
  const { FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience, FLYERBASE_JWKS_URL: jwksUrl, FLYERBASE_FIREBASE_PROJECT: project } = env;
  const missing = Object.entries({ FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience }).filter(([, v]) => !v);
  if (!issuer || !audience) throw new Error(`${needs} ${missing.map(([k]) => k).join(" and ")} to check its callers' tokens`);
  const ours = checkAt(jwksUrl ? "FLYERBASE_JWKS_URL" : "FLYERBASE_ISSUER", () => tokenCheck({ issuer, audience, jwksUrl }));
  const firebases = project ? checkAt("FLYERBASE_FIREBASE_JWKS_URL", () => firebaseTokenCheck(project, env.FLYERBASE_FIREBASE_JWKS_URL)) : undefined;
  // Each check insists on its own issuer, so what the token says of it only picks the check.
  return async (token) => {
    const from = issuerOf(token);
    if (from === issuer || !String(from).startsWith("https://securetoken.google.com/")) return ours(token);
    if (!firebases) throw new BadToken("it is from Firebase Authentication, which needs FLYERBASE_FIREBASE_PROJECT");
    return firebases(token);
  };
}

/**
 * What a person's token of Flyerbase says, with its facts also where Firebase has
 * them, as imported rules see it (firebaseToken in internal/caller). A custom claim
 * never hides a fact.
 */
export function asFirebases(t: Record<string, unknown>): Record<string, unknown> {
  const provider = t.sign_in_provider as string | undefined;
  const firebase = provider && {
    sign_in_provider: provider,
    ...(t.sign_in_sub ? { identities: { [provider]: [t.sign_in_sub] } } : {}),
    ...(t.sign_in_attributes ? { sign_in_attributes: t.sign_in_attributes } : {}),
  };
  return { ...(t.claims as object | undefined), ...t, ...(firebase ? { firebase } : {}), user_id: t.sub };
}

/** The issuer that a token names. Nothing of it is checked. */
function issuerOf(token: string): unknown {
  try {
    return readPart(token.split(".")[1] ?? "").iss;
  } catch {
    return undefined;
  }
}

/** Makes the check: it resolves to what a good token says, and else throws BadToken or NoKeys. */
export function tokenCheck({ issuer, audience, jwksUrl, alg = "ES256", cacheFor = 5 * 60_000, claims }: TokenCheckOptions): Check {
  const url = new URL(jwksUrl || `${issuer.replace(/\/+$/, "")}/.well-known/jwks.json`);
  let keys: Map<string, KeyObject> | undefined;
  let fetched = 0;
  let inflight: Promise<void> | undefined;

  const refresh = () =>
    (inflight ??= (async () => {
      try {
        const res = await fetch(url, { signal: AbortSignal.timeout(fetchTimeout) });
        if (!res.ok) throw new Error(`status ${res.status}`);
        keys = readKeys(await res.json(), alg);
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
    if (header.alg !== alg) throw new BadToken(`it is not signed with ${alg}`);
    if (header.crit !== undefined) throw new BadToken("its header asks for something unknown (crit)");
    const key = await keyOf(typeof header.kid === "string" ? header.kid : "");
    const signature = Buffer.from(parts[2], "base64url");
    if (!verify("sha256", Buffer.from(`${parts[0]}.${parts[1]}`), alg === "ES256" ? { key, dsaEncoding: "ieee-p1363" } : key, signature)) throw new BadToken("its signature is wrong");
    const payload = readPart(parts[1]);
    const { iss, aud, sub, exp, nbf } = payload;
    const now = Date.now() / 1000;
    if (iss !== issuer) throw new BadToken("it is from another issuer");
    if (!(Array.isArray(aud) ? aud : [aud]).includes(audience)) throw new BadToken("it is for another audience");
    if (typeof exp !== "number" || now > exp + leeway) throw new BadToken("it has ended", true);
    if (nbf !== undefined && (typeof nbf !== "number" || now + leeway < nbf)) throw new BadToken("it isn't good yet");
    if (typeof sub !== "string" || !sub) throw new BadToken("it names nobody (sub)");
    claims?.(payload, now);
    return payload;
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

function readKeys(set: unknown, alg: "ES256" | "RS256"): Map<string, KeyObject> {
  const list = (set as { keys?: unknown } | null)?.keys;
  if (!Array.isArray(list)) throw new Error("it isn't a JWKS");
  const out = new Map<string, KeyObject>();
  for (const k of list as (JsonWebKey & { kid?: string; use?: string; alg?: string })[]) {
    if (alg === "ES256" ? k?.kty !== "EC" || k.crv !== "P-256" : k?.kty !== "RSA") continue;
    if ((k.use && k.use !== "sig") || (k.alg && k.alg !== alg)) continue;
    try {
      out.set(k.kid ?? "", createPublicKey({ key: alg === "ES256" ? { kty: k.kty, crv: k.crv, x: k.x, y: k.y } : { kty: k.kty, n: k.n, e: k.e }, format: "jwk" }));
    } catch {
      // One that can't be read is none.
    }
  }
  return out;
}
