// Remote Config: flags from the Config API, read over the OpenFeature Remote
// Evaluation Protocol (OFREP) bulk endpoint. See docs/config.md.

/** The evaluation context sent with each fetch. */
export type EvaluationContext = { [key: string]: unknown };

/** One flag as the server evaluated it. */
export interface FlagDetails {
  key: string;
  /** undefined when the flag errored or isn't in the set. */
  value?: unknown;
  variant?: string;
  reason?: string;
  /** OFREP error code, such as FLAG_NOT_FOUND or TYPE_MISMATCH. */
  errorCode?: string;
  errorDetails?: string;
  metadata?: { [key: string]: unknown };
}

export interface RemoteConfigOptions {
  /**
   * Your own evaluation context. A signed-in caller's targetingKey and the
   * flyerbase attribute are set by the server from the token; a guest's
   * targetingKey is kept, so set one per device for sticky rollouts.
   */
  context?: EvaluationContext;
  /** Seconds between background fetches while onUpdate listeners exist. Default 60. */
  refreshInterval?: number;
}

/** The keys whose value, variant or error changed in a fetch. */
export type ConfigUpdate = { changed: string[] };

/** @internal What RemoteConfig needs from the client. */
export interface ConfigTransport {
  url: string;
  fetcher: typeof fetch;
  headers(extra?: Record<string, string>): Promise<Record<string, string>>;
  error(status: number, message: string): Error;
}

const same = (a?: FlagDetails, b?: FlagDetails) =>
  JSON.stringify([a?.value, a?.variant, a?.errorCode]) === JSON.stringify([b?.value, b?.variant, b?.errorCode]);

/**
 * Flags evaluated for the caller. Reads are synchronous and never throw:
 * they return the last values fetched, or the default you pass.
 */
export class RemoteConfig {
  private flags = new Map<string, FlagDetails>();
  private etag?: string;
  private context: EvaluationContext;
  private readonly interval: number;
  private readonly listeners = new Set<(u: ConfigUpdate) => void>();
  private timer?: ReturnType<typeof setTimeout>;
  private notBefore = 0;
  private inflight?: Promise<boolean>;
  private fetchedAt?: Date;

  constructor(
    private readonly t: ConfigTransport,
    opts: RemoteConfigOptions = {},
  ) {
    this.context = { ...opts.context };
    this.interval = Math.max(0.01, opts.refreshInterval ?? 60) * 1000;
  }

  /**
   * Fetches the flags and makes them current. It resolves true when any
   * value changed. While a 429's Retry-After lasts it resolves false
   * without asking. A server error or a network failure rejects and keeps
   * the values from the last good fetch.
   */
  fetchAndActivate(): Promise<boolean> {
    this.inflight ??= this.fetch().finally(() => (this.inflight = undefined));
    return this.inflight;
  }

  private async fetch(): Promise<boolean> {
    if (Date.now() < this.notBefore) return false;
    const extra: Record<string, string> = { "Content-Type": "application/json" };
    if (this.etag) extra["If-None-Match"] = this.etag;
    const res = await this.t.fetcher(this.t.url + "/ofrep/v1/evaluate/flags", {
      method: "POST",
      headers: await this.t.headers(extra),
      body: JSON.stringify({ context: this.context }),
    });
    if (res.status === 304) {
      this.fetchedAt = new Date();
      return false;
    }
    const text = await res.text();
    let json: { flags?: FlagDetails[]; errorCode?: string; errorDetails?: string; error?: string } | undefined;
    try {
      json = text ? JSON.parse(text) : undefined;
    } catch {
      json = undefined;
    }
    if (res.status === 429) {
      const s = Number(res.headers.get("Retry-After"));
      this.notBefore = Date.now() + (Number.isFinite(s) && s > 0 ? s : 60) * 1000;
    }
    if (!res.ok) {
      throw this.t.error(res.status, json?.errorDetails ?? json?.error ?? json?.errorCode ?? res.statusText);
    }
    const next = new Map<string, FlagDetails>();
    for (const f of json?.flags ?? []) if (f && typeof f.key === "string") next.set(f.key, f);
    const changed = [...new Set([...this.flags.keys(), ...next.keys()])]
      .filter((k) => !same(this.flags.get(k), next.get(k)))
      .sort();
    this.flags = next;
    this.etag = res.headers.get("ETag") ?? undefined;
    this.fetchedAt = new Date();
    if (changed.length > 0) for (const fn of this.listeners) fn({ changed });
    return changed.length > 0;
  }

  /** Replaces your evaluation context and fetches again. */
  setContext(context: EvaluationContext): Promise<boolean> {
    this.context = { ...context };
    this.etag = undefined; // the server's ETag is for the old context
    return this.fetchAndActivate();
  }

  /** When the last fetch succeeded, or undefined before the first. */
  get lastFetchTime(): Date | undefined {
    return this.fetchedAt;
  }

  /** Every flag from the last fetch, by key. */
  getAll(): { [key: string]: FlagDetails } {
    return Object.fromEntries(this.flags);
  }

  /** A flag as the server evaluated it; errorCode FLAG_NOT_FOUND when absent. */
  getDetails(key: string): FlagDetails {
    return this.flags.get(key) ?? { key, errorCode: "FLAG_NOT_FOUND" };
  }

  getBoolean(key: string, defaultValue: boolean): boolean {
    return this.typed(key, defaultValue, (v) => typeof v === "boolean");
  }

  getString(key: string, defaultValue: string): string {
    return this.typed(key, defaultValue, (v) => typeof v === "string");
  }

  getNumber(key: string, defaultValue: number): number {
    return this.typed(key, defaultValue, (v) => typeof v === "number");
  }

  getObject<T extends object>(key: string, defaultValue: T): T {
    return this.typed(key, defaultValue, (v) => typeof v === "object" && v !== null);
  }

  private typed<T>(key: string, d: T, ok: (v: unknown) => boolean): T {
    const f = this.flags.get(key);
    return f && !f.errorCode && ok(f.value) ? (f.value as T) : d;
  }

  /**
   * Calls fn with the changed keys whenever a fetch changes a value, like
   * Firebase's onConfigUpdate. While any listener is registered the flags
   * are fetched every refreshInterval, and not while the page is hidden.
   * Failed background fetches are retried at the next interval.
   */
  onUpdate(fn: (u: ConfigUpdate) => void): () => void {
    this.listeners.add(fn);
    if (this.listeners.size === 1) this.schedule(0);
    return () => {
      this.listeners.delete(fn);
      if (this.listeners.size === 0) {
        clearTimeout(this.timer);
        this.timer = undefined;
      }
    };
  }

  private schedule(ms: number) {
    clearTimeout(this.timer);
    this.timer = setTimeout(async () => {
      const doc = (globalThis as { document?: { visibilityState?: string } }).document;
      if (doc?.visibilityState !== "hidden") await this.fetchAndActivate().catch(() => undefined);
      if (this.listeners.size > 0) this.schedule(Math.max(this.interval, this.notBefore - Date.now()));
    }, ms);
  }

  /** Removes every onUpdate listener and stops background fetches; reads keep the last values. */
  stop(): void {
    this.listeners.clear();
    clearTimeout(this.timer);
    this.timer = undefined;
  }
}
