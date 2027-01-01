// verifyIdToken for code that checks its callers itself, such as an onRequest
// function or an Express app. Import it from "@flyerbase/firebase-bridge/auth"
// in place of the one of firebase-admin/auth.

import { BadToken, callerCheck, NoKeys, type Check } from "./id-token.js";

/** What a good token says, and the caller's uid. */
export interface IdToken {
  uid: string;
  sub: string;
  iss: string;
  aud: string | string[];
  exp: number;
  [claim: string]: unknown;
}

/** Why a token isn't taken. The message never has any of the token. */
export class TokenError extends Error {
  constructor(
    /** auth/id-token-expired and auth/argument-error are Firebase's. auth/keys-unavailable says nothing about the token: answer 503. */
    readonly code: "auth/id-token-expired" | "auth/argument-error" | "auth/keys-unavailable",
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options);
    this.name = "TokenError";
  }
}

let check: Check | undefined;

/**
 * A token of Flyerbase with its facts also where Firebase has them, as imported
 * rules see it (firebaseToken in internal/caller). A custom claim never hides a fact.
 */
function asFirebases({ claims: custom, ...t }: Record<string, unknown>): IdToken {
  const provider = t.sign_in_provider as string | undefined;
  const firebase = provider && {
    sign_in_provider: provider,
    ...(t.sign_in_sub ? { identities: { [provider]: [t.sign_in_sub] } } : {}),
    ...(t.sign_in_attributes ? { sign_in_attributes: t.sign_in_attributes } : {}),
  };
  return { ...(custom as object | undefined), ...t, ...(firebase ? { firebase } : {}), user_id: t.sub, uid: t.sub } as unknown as IdToken;
}

/**
 * Checks the token of a person who signed in: one that Flyerbase's Auth API gave
 * or, with FLYERBASE_FIREBASE_PROJECT, Firebase Authentication. It takes the same
 * variables as an onCall function. Rejects with a TokenError if it isn't good.
 * It doesn't know whether the person was disabled or signed out since, so it
 * refuses to be asked with checkRevoked.
 */
export async function verifyIdToken(token: string, ...rest: unknown[]): Promise<IdToken> {
  if (rest[0]) throw new Error("verifyIdToken: checkRevoked isn't there. Ask the Auth API's /v1/introspect (docs/auth-api.md, \"Checking a token in your own server\")");
  check ??= callerCheck(process.env, "verifyIdToken needs");
  try {
    if (typeof token !== "string") throw new BadToken("it is not a text");
    const claims = await check(token);
    // Flyerbase's tokens say whose they are. Firebase's are of people only.
    if (claims.iss !== process.env.FLYERBASE_ISSUER) return { ...claims, uid: claims.sub } as IdToken;
    if (claims.kind !== "user") throw new BadToken("it is of an agent or a workload, not of a person");
    return asFirebases(claims);
  } catch (err) {
    if (err instanceof BadToken) throw new TokenError(err.ended ? "auth/id-token-expired" : "auth/argument-error", `the ID token isn't good: ${err.message}`);
    if (err instanceof NoKeys) throw new TokenError("auth/keys-unavailable", `the ID token can't be checked now: ${err.message}`, { cause: err });
    throw err;
  }
}
