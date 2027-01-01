// Server code that looks after users, with the names, answers and error codes of
// firebase-admin/auth, over the calls of Flyerbase's Auth API (docs/auth-api.md,
// "Managing users from a server"). What the Auth API can't do is an error: it
// must never look done.

import { readFile } from "node:fs/promises";
import { exchangedToken } from "./token.js";

/** Why a call failed. The codes are Firebase's. */
export class AuthError extends Error {
  constructor(
    /** e.g. auth/user-not-found */
    readonly code: string,
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options);
    this.name = "AuthError";
  }
}

export interface UsersOptions {
  /** Base URL of the Auth API. Without it, FLYERBASE_AUTH_URL. */
  url?: string;
  /** Gives a token of a workload with the role admin. Without it, the pod's own is exchanged. */
  token?: () => Promise<string>;
}

/** A UserRecord of Firebase, with the roles that Flyerbase keeps beside the claims. */
export interface ManagedUser {
  uid: string;
  email?: string;
  emailVerified: boolean;
  displayName?: string;
  disabled: boolean;
  /** lastSignInTime is null: the Auth API doesn't say. */
  metadata: { creationTime: string; lastSignInTime: null };
  /** providerId is google.com or apple.com, and else the provider's issuer. */
  providerData: { providerId: string; uid: string }[];
  /** Not there without any, as in Firebase. */
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  customClaims?: Record<string, any>;
  roles: string[];
}

export interface UpdateRequest {
  email?: string;
  emailVerified?: boolean;
  /** null removes the name. */
  displayName?: string | null;
  password?: string;
  disabled?: boolean;
}

export interface CreateRequest extends UpdateRequest {
  uid?: string;
}

export type UserIdentifier = { uid: string } | { email: string };

export interface GetUsersResult {
  users: ManagedUser[];
  notFound: UserIdentifier[];
}

export interface ListUsersResult {
  users: ManagedUser[];
  pageToken?: string;
}

/** A token of a user, as they get it when they sign in. */
export interface MintedToken {
  access_token: string;
  expires_in: number;
}

interface Profile {
  uid: string;
  email: string;
  emailVerified: boolean;
  displayName: string;
  providers: { issuer: string; sub: string }[] | null;
  roles: string[] | null;
  claims: Record<string, unknown> | null;
  disabled: boolean;
  createdAt: string;
}

const codes: Record<string, string> = {
  not_found: "auth/user-not-found",
  email_already_in_use: "auth/email-already-exists",
  uid_already_in_use: "auth/uid-already-exists",
  weak_password: "auth/invalid-password",
  invalid_request: "auth/argument-error",
  invalid_grant: "auth/invalid-credential",
  access_denied: "auth/insufficient-permission",
  not_offered: "auth/operation-not-allowed",
  too_many_requests: "auth/too-many-requests",
};

const providerIds: Record<string, string> = {
  "https://accounts.google.com": "google.com",
  "https://appleid.apple.com": "apple.com",
};

const changeable = ["email", "emailVerified", "displayName", "password", "disabled"];

export class Users {
  #opts: UsersOptions;
  #api: { url: string; token: () => Promise<string> } | undefined;

  constructor(opts: UsersOptions = {}) {
    this.#opts = opts;
  }

  async getUser(uid: string): Promise<ManagedUser> {
    return this.#one({ uid: text("uid", uid) });
  }

  async getUserByEmail(email: string): Promise<ManagedUser> {
    return this.#one({ email: text("email", email) });
  }

  /** At most 100 at once, in no order. */
  async getUsers(identifiers: UserIdentifier[]): Promise<GetUsersResult> {
    if (!Array.isArray(identifiers) || identifiers.length > 100) throw new AuthError("auth/maximum-user-count-exceeded", "getUsers takes a list of at most 100");
    const uids: string[] = [];
    const emails: string[] = [];
    for (const id of identifiers) {
      const [name, ...more] = Object.keys(id);
      if (more.length > 0 || (name !== "uid" && name !== "email")) throw new AuthError("auth/argument-error", "the Auth API finds people by uid or email only");
      (name === "uid" ? uids : emails).push(text(name, (id as Record<string, unknown>)[name]));
    }
    const found = new Map<string, ManagedUser>();
    const take = (users: Profile[]) => users.forEach((u) => found.set(u.uid, record(u)));
    if (uids.length > 0) take(await this.#lookup({ uids }));
    const missing = new Set<string>();
    for (const email of new Set(emails)) {
      const users = await this.#lookup({ email });
      if (users.length === 0) missing.add(email);
      take(users);
    }
    return {
      users: [...found.values()],
      notFound: identifiers.filter((id) => ("uid" in id ? !found.has(id.uid) : missing.has(id.email))),
    };
  }

  async listUsers(maxResults = 1000, pageToken?: string): Promise<ListUsersResult> {
    const page = await this.#call<{ users: Profile[] | null; nextPageToken?: string }>("accounts:list", { pageSize: maxResults, pageToken });
    return { users: (page.users ?? []).map(record), ...(page.nextPageToken ? { pageToken: page.nextPageToken } : {}) };
  }

  async createUser(properties: CreateRequest): Promise<ManagedUser> {
    known("createUser", properties, ["uid", ...changeable]);
    return record(await this.#call<Profile>("accounts:create", { ...properties, displayName: properties.displayName ?? undefined }));
  }

  /** disabled is a change of its own: if the other one fails, somebody to be disabled is, and somebody to be enabled isn't. */
  async updateUser(uid: string, properties: UpdateRequest): Promise<ManagedUser> {
    text("uid", uid);
    known("updateUser", properties, changeable);
    const { disabled, ...rest } = properties;
    const change = { ...rest, displayName: rest.displayName === null ? "" : rest.displayName };
    if (disabled === true) await this.#call("accounts:setDisabled", { uid, disabled });
    if (Object.values(change).some((v) => v !== undefined)) await this.#call("accounts:update", { uid, ...change });
    if (disabled === false) await this.#call("accounts:setDisabled", { uid, disabled });
    return this.getUser(uid);
  }

  async deleteUser(uid: string): Promise<void> {
    await this.#call("accounts:delete", { uid: text("uid", uid) });
  }

  /** One after the other. Somebody who isn't there counts as deleted, as in Firebase. */
  async deleteUsers(uids: string[]): Promise<{ successCount: number; failureCount: number; errors: { index: number; error: AuthError }[] }> {
    if (!Array.isArray(uids) || uids.length > 1000) throw new AuthError("auth/maximum-user-count-exceeded", "deleteUsers takes a list of at most 1000");
    const errors: { index: number; error: AuthError }[] = [];
    for (const [index, uid] of uids.entries()) {
      try {
        await this.deleteUser(uid);
      } catch (error) {
        if (!(error instanceof AuthError)) throw error;
        if (error.code !== "auth/user-not-found") errors.push({ index, error });
      }
    }
    return { successCount: uids.length - errors.length, failureCount: errors.length, errors };
  }

  /** Replaces every custom claim. The user's roles stay: accounts:setClaims changes them. */
  async setCustomUserClaims(uid: string, customUserClaims: object | null): Promise<void> {
    if (customUserClaims === undefined || typeof customUserClaims !== "object" || Array.isArray(customUserClaims)) {
      throw new AuthError("auth/argument-error", "the claims are an object, or null for none");
    }
    // As JSON has them: what is undefined isn't there.
    const set = JSON.parse(JSON.stringify(customUserClaims ?? {})) as Record<string, unknown>;
    let has: Record<string, unknown> = (await this.getUser(uid)).customClaims ?? {};
    let first = true;
    for (;;) {
      const remove = Object.keys(has).filter((name) => !Object.hasOwn(set, name));
      if (remove.length === 0 && (!first || Object.keys(set).length === 0)) return;
      // The answer shows a claim that somebody else added in between.
      has = (await this.#call<{ claims: Record<string, unknown> | null }>("accounts:updateClaims", { uid, set, remove })).claims ?? {};
      first = false;
    }
  }

  /** Signs the user out everywhere. Tokens that are out end within seconds, not only the refresh tokens. */
  async revokeRefreshTokens(uid: string): Promise<void> {
    await this.#call("accounts:signOut", { uid: text("uid", uid) });
  }

  async generateSignInWithEmailLink(email: string, settings: { url: string }): Promise<string> {
    return this.#link("accounts:createSignInLink", email, settings);
  }

  async generatePasswordResetLink(email: string, settings: { url: string }): Promise<string> {
    return this.#link("accounts:createPasswordResetLink", email, settings);
  }

  /** Always fails: there is nothing that a client could give to signInWithCustomToken. See mintToken. */
  async createCustomToken(..._: unknown[]): Promise<never> {
    throw new AuthError("auth/operation-not-allowed", "Flyerbase has no custom tokens to sign in with. mintToken gives the user's token itself, which the client sends as it is");
  }

  /** The user's own token, with claims for this token only. create makes a user who isn't there. */
  async mintToken(uid: string, options: { claims?: object; expiresIn?: number; create?: boolean } = {}): Promise<MintedToken> {
    return this.#call("accounts:mintToken", { uid: text("uid", uid), ...options });
  }

  async #link(call: string, email: string, settings: { url: string }): Promise<string> {
    return (await this.#call<{ link: string }>(call, { email: text("email", email), returnUrl: text("url", settings?.url) })).link;
  }

  async #one(who: { uid: string } | { email: string }): Promise<ManagedUser> {
    const [user] = await this.#lookup(who);
    if (!user) throw new AuthError("auth/user-not-found", "there is no such user");
    return record(user);
  }

  async #lookup(body: object): Promise<Profile[]> {
    return (await this.#call<{ users: Profile[] }>("accounts:lookup", body)).users;
  }

  async #call<T>(call: string, body: object): Promise<T> {
    // Only now: a codebase is also loaded where nothing of this is set, to see what it exports.
    const api = (this.#api ??= connect(this.#opts));
    let status: number;
    let answer: { error?: string; error_description?: string };
    try {
      const token = await api.token();
      const res = await fetch(`${api.url}/v1/${call}`, {
        method: "POST",
        headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(30_000),
      });
      status = res.status;
      answer = (await res.json()) as typeof answer;
    } catch (err) {
      throw new AuthError("auth/internal-error", `${call}: ${err instanceof Error ? err.message : String(err)}`, { cause: err });
    }
    if (status === 200) return answer as T;
    throw new AuthError(codes[answer.error ?? ""] ?? "auth/internal-error", `${call}: ${status} ${answer.error_description ?? answer.error ?? ""}`.trim());
  }
}

function connect(opts: UsersOptions): { url: string; token: () => Promise<string> } {
  const url = (opts.url ?? process.env.FLYERBASE_AUTH_URL ?? "").replace(/\/+$/, "");
  if (!url) throw new Error("getAuth needs FLYERBASE_AUTH_URL, the address of the Auth API");
  const file = process.env.FLYERBASE_SA_TOKEN_FILE ?? "/var/run/secrets/flyerbase/token";
  return { url, token: opts.token ?? exchangedToken(url, () => readFile(file, "utf8")) };
}

function text(name: string, value: unknown): string {
  if (typeof value !== "string" || value === "") throw new AuthError(`auth/invalid-${name}`, `${name} is a text that isn't empty`);
  return value;
}

/** Refuses what would get lost, such as phoneNumber, photoURL or multiFactor. */
function known(call: string, properties: object, names: string[]): void {
  for (const [name, value] of Object.entries(properties ?? {})) {
    if (value !== undefined && !names.includes(name)) throw new AuthError("auth/argument-error", `${call}: Flyerbase's Auth API can't set ${name}. Keep it in a document of the user's`);
  }
}

function record(u: Profile): ManagedUser {
  const claims = u.claims ?? {};
  return {
    uid: u.uid,
    ...(u.email ? { email: u.email } : {}),
    emailVerified: u.emailVerified,
    ...(u.displayName ? { displayName: u.displayName } : {}),
    disabled: u.disabled,
    metadata: { creationTime: new Date(u.createdAt).toUTCString(), lastSignInTime: null },
    // An address that signs in with a link is there as a hash of it.
    providerData: (u.providers ?? []).filter((p) => p.issuer !== "email").map((p) => ({ providerId: providerIds[p.issuer] ?? p.issuer, uid: p.sub })),
    ...(Object.keys(claims).length > 0 ? { customClaims: claims } : {}),
    roles: u.roles ?? [],
  };
}
