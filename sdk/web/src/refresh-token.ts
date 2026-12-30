// A token source for the client that stays signed in: it gets access tokens
// from the Auth API with a refresh token, before the last one ends.

import { FlyerbaseError } from "./index.js";

/** Options for refreshToken(). */
export interface RefreshTokenOptions {
  /** Base URL of the Auth API, e.g. https://auth.example.com. */
  url: string;
  /** The refresh token that a sign-in, or onRefreshToken, gave the app. */
  refreshToken: string;
  /**
   * Hears of each new refresh token, so that the app can save it. It is used
   * from then on, also if this throws: an app that couldn't save it stays
   * signed in until it is loaded again.
   */
  onRefreshToken?: (token: string) => void;
  /** Called once if the Auth API refuses the refresh token: ask for a new sign-in. */
  onSignedOut?: () => void;
  /** fetch to use for the Auth API; defaults to the global one. */
  fetch?: typeof fetch;
}

/** What refreshToken() gives: the client's token option, with two methods. */
export interface RefreshSession {
  /** A token that is good now, from the Auth API if the last one is about to end. */
  (): Promise<string>;
  /**
   * Gets a new token right away, for example after somebody's claims changed,
   * and uses it from then on. It fails if there is none to be had; requests
   * then go on with the last one while that is good.
   */
  refresh(): Promise<string>;
  /** Forgets both tokens. Requests after it fail with a FlyerbaseError of status 401. */
  signOut(): void;
}

/** How long before its end a token is replaced; one with a shorter life, halfway. */
const renewBefore = 60_000;

/** How long the Auth API may take to answer before it counts as out of reach. */
const patience = 10_000;

/**
 * A token source that stays signed in for as long as a refresh token is good:
 * new Flyerbase({ url, token: refreshToken({ url: authUrl, refreshToken }) }).
 */
export function refreshToken(opts: RefreshTokenOptions): RefreshSession {
  if (!opts.url?.trim()) throw new Error("refreshToken needs the address of the Auth API");
  if (!opts.refreshToken?.trim()) throw new Error("refreshToken needs a refresh token");
  const endpoint = `${opts.url.trim().replace(/\/+$/, "")}/v1/token`;
  const fetchFn = opts.fetch ?? globalThis.fetch.bind(globalThis);

  let refresh: string | undefined = opts.refreshToken; // undefined once signed out
  let access: { token: string; renewAt: number; endsAt: number } | undefined;
  let asking: Promise<string> | undefined;
  let next: Promise<string> | undefined;

  const signedOut = () => new FlyerbaseError(401, "signed out");
  const forget = () => {
    refresh = undefined;
    access = undefined;
  };

  const ask = async (): Promise<string> => {
    if (refresh === undefined) throw signedOut();
    const started = Date.now(); // the token's life began after this
    let status = 0;
    let answer: { access_token?: unknown; refresh_token?: unknown; expires_in?: unknown } | null = null;
    try {
      const res = await fetchFn(endpoint, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ grant_type: "refresh_token", refresh_token: refresh }).toString(),
        signal: AbortSignal.timeout(patience),
      });
      status = res.status;
      if (res.ok) answer = await res.json();
    } catch {
      // Out of reach, or no JSON. The error may quote the request or the
      // answer, and so a token: it isn't passed on.
    }
    if (refresh === undefined) throw signedOut(); // by signOut(), in the meantime
    if (status === 400 || status === 401 || status === 403) {
      forget();
      try {
        opts.onSignedOut?.();
      } catch {
        // The app's own fault. What the request gets is that nobody is signed in.
      }
      throw signedOut();
    }
    if (typeof answer?.access_token !== "string" || !answer.access_token) {
      // Not a FlyerbaseError, which would be the Data API's answer: to the
      // client this is being offline, so it reads from its cache and keeps
      // the writes that wait.
      throw new Error(status === 0 ? "the Auth API can't be reached" : `the Auth API gave no token (HTTP ${status})`);
    }
    const life = Math.max(0, Number(answer.expires_in) || 0) * 1000;
    const token = answer.access_token;
    access = { token, renewAt: started + life - Math.min(renewBefore, life / 2), endsAt: started + life };
    if (typeof answer.refresh_token === "string" && answer.refresh_token && answer.refresh_token !== refresh) {
      refresh = answer.refresh_token;
      try {
        opts.onRefreshToken?.(refresh);
      } catch {
        // The app couldn't save it. The request is none the worse for that.
      }
      if (refresh === undefined) throw signedOut(); // by the callback
    }
    return token;
  };

  /** Asks the Auth API, or waits for the question that is on its way. */
  const renew = (): Promise<string> =>
    (asking ??= ask().finally(() => {
      asking = undefined;
    }));

  const session = async (): Promise<string> => {
    if (refresh === undefined) throw signedOut();
    if (access && Date.now() < access.renewAt) return access.token;
    try {
      return await renew();
    } catch (e) {
      if (access && Date.now() < access.endsAt) return access.token;
      throw e;
    }
  };

  return Object.assign(session, {
    refresh: (): Promise<string> => {
      if (!asking) return renew();
      // The answer on its way may be from before what the caller wants to see
      // in the token, so ask again after it: not beside it, as its refresh
      // token may be good only once.
      return (next ??= asking
        .catch(() => undefined)
        .then(() => {
          next = undefined;
          return renew();
        }));
    },
    signOut: forget,
  });
}
