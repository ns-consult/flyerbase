// What server code of a Firebase app uses of firebase-admin/auth: verifyIdToken to
// check its callers itself, such as in an onRequest function or an Express app, and
// getAuth to look after users. Import them from "@flyerbase/firebase-bridge/auth".

import { Users } from "./manage-users.js";
import { asFirebases, BadToken, callerCheck, NoKeys, type Check } from "./id-token.js";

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
    options?: { cause?: unknown },
  ) {
    super(message, options);
    this.name = "TokenError";
  }
}

let check: Check | undefined;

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
    const { claims: _, ...facts } = asFirebases(claims);
    return { ...facts, uid: claims.sub } as unknown as IdToken;
  } catch (err) {
    if (err instanceof BadToken) throw new TokenError(err.ended ? "auth/id-token-expired" : "auth/argument-error", `the ID token isn't good: ${err.message}`);
    if (err instanceof NoKeys) throw new TokenError("auth/keys-unavailable", `the ID token can't be checked now: ${err.message}`, { cause: err });
    throw err;
  }
}

export { AuthError, type CreateRequest, type GetUsersResult, type ListUsersResult, type ManagedUser, type MintedToken, type UpdateRequest, type UserIdentifier, type UsersOptions } from "./manage-users.js";

/** The Auth of firebase-admin/auth, for the users of Flyerbase's Auth API. */
export class Auth extends Users {
  /** The same as the function verifyIdToken. */
  verifyIdToken(token: string, ...rest: unknown[]): Promise<IdToken> {
    return verifyIdToken(token, ...rest);
  }
}

let own: Auth | undefined;

/**
 * Looks after users as the function or the pod that it runs in. Needs
 * FLYERBASE_AUTH_URL at the first call, and the role admin. Elsewhere make a
 * new Auth({url, token}). An app of firebase-admin may be given, as in
 * Firebase's getAuth(app), and makes no difference.
 */
export function getAuth(_app?: unknown): Auth {
  return (own ??= new Auth());
}
