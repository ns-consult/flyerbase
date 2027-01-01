// Runs a blocking function made with firebase-functions, such as
// beforeUserCreated, as a hook of Flyerbase's Auth API (docs/auth-api.md,
// "Blocking hooks"). Whatever goes wrong keeps the person out.

import { createServer, type Server } from "node:http";
import { endpointOf, isFirstGen } from "./endpoint.js";
import { initTaskFunction, providerIds, toUserRecord } from "./run-function.js";

type Values = Record<string, unknown>;
type Handler = ((...args: unknown[]) => unknown) & { run(...args: unknown[]): unknown };

/** A blocking function, and the hook that it is for. */
export interface Blocking {
  hook: "beforeUserCreated" | "beforeUserSignedIn";
  /** What the function answers to the Auth API's request, as the hook's answer. */
  call(request: HookRequest): Promise<Values>;
}

interface HookRequest {
  hook: string;
  project: string;
  user: Values & { uid: string };
  provider?: { issuer: string; sub: string };
  signIn?: { provider: string; sub?: string; attributes?: Values };
  ipAddress?: string;
  userAgent?: string;
}

const kinds: Record<string, Blocking["hook"]> = { beforeCreate: "beforeUserCreated", beforeSignIn: "beforeUserSignedIn" };
const eventType = "providers/cloud.auth/eventTypes/user.";

/** The export, if it is a blocking function. Throws an error if it is one that no hook can stand for. */
export function blocking(name: string, exported: unknown): Blocking | undefined {
  const endpoint = endpointOf(exported);
  const trigger = endpoint?.blockingTrigger;
  if (!trigger) return undefined;
  const kind = trigger.eventType.slice(trigger.eventType.lastIndexOf(".") + 1);
  if (!Object.hasOwn(kinds, kind)) throw new Error(`${name} blocks at ${kind}, which is not supported: Flyerbase has hooks only for ${Object.values(kinds).join(" and ")}`);
  const tokens = Object.entries(trigger.options ?? {}).filter(([, wanted]) => wanted).map(([option]) => option);
  if (tokens.length > 0) throw new Error(`${name} asks for the provider's tokens (${tokens.join(", ")}), which is not supported: Flyerbase doesn't pass them on`);
  const fn = exported as Handler;
  const first = isFirstGen(endpoint);
  let started: Promise<void> | undefined;
  return {
    hook: kinds[kind],
    async call(request) {
      if (!first) {
        // This runs onInit.
        started ??= initTaskFunction(fn).catch((err: unknown) => {
          started = undefined;
          throw err;
        });
        await started;
      }
      const { user, context } = toEvent(request, kind);
      const answer = first ? fn.run(user, context) : fn.run(Object.defineProperty(context, "data", { value: user, enumerable: true }));
      return toAnswer(name, kind, ((await answer) ?? {}) as Values);
    },
  };
}

/** The user and the context that Firebase would hand over. */
function toEvent({ user: u, provider, signIn, project, ...caller }: HookRequest, kind: string): { user: Values; context: Values } {
  const { metadata, ...record } = toUserRecord(u as Parameters<typeof toUserRecord>[0]) as Values & { metadata?: { createdAt: string } };
  const created = metadata ? new Date(metadata.createdAt).toUTCString() : null;
  const now = new Date();
  // An email link is a password to Firebase too.
  const method = signIn?.provider || (provider && (providerIds[provider.issuer] ?? provider.issuer)) || "password";
  const context: Values = {
    eventId: crypto.randomUUID(),
    eventType: `${eventType}${kind}:${method}`,
    authType: "USER",
    resource: { service: "identitytoolkit.googleapis.com", name: `projects/${process.env.GCLOUD_PROJECT || project}` },
    timestamp: now.toUTCString(),
    additionalUserInfo: { providerId: method, profile: signIn?.attributes, isNewUser: kind === "beforeCreate", email: record.email, phoneNumber: record.phoneNumber },
    credential: signIn?.attributes ? { claims: signIn.attributes, providerId: method, signInMethod: method } : null,
    params: {},
  };
  // A function that lets nobody in from some addresses has to hear that there is none to check.
  for (const key of ["ipAddress", "userAgent", "locale"] as const) {
    const told = key === "locale" ? undefined : caller[key];
    if (told !== undefined) {
      context[key] = told;
      continue;
    }
    Object.defineProperty(context, key, {
      enumerable: false,
      get() {
        throw new Error(`the function reads ${key}, which Flyerbase's Auth API didn't tell`);
      },
    });
  }
  return {
    user: {
      emailVerified: false,
      disabled: false,
      ...record,
      metadata: { creationTime: created, lastSignInTime: kind === "beforeSignIn" ? now.toUTCString() : created },
      tokensValidAfterTime: null,
      multiFactor: null,
    },
    context,
  };
}

/** The hook's answer for what the function returned. */
function toAnswer(name: string, kind: string, { customClaims, sessionClaims, displayName, emailVerified, disabled, ...rest }: Values): Values {
  const unknown = Object.keys(rest).filter((k) => rest[k] !== undefined);
  if (unknown.length > 0) console.warn(`${name}: ${unknown.join(", ")} of its answer has no counterpart in Flyerbase`);
  const answer: Values = {};
  if (customClaims !== undefined) {
    const { roles, ...claims } = (customClaims ?? {}) as Values;
    const ours = Array.isArray(roles) && roles.every((r) => typeof r === "string"); // as an import takes them
    answer.claims = ours || roles === undefined ? claims : { roles, ...claims };
    answer.roles = ours ? roles : [];
  }
  if (sessionClaims && kind === "beforeSignIn") answer.sessionClaims = sessionClaims;
  if (displayName !== undefined) answer.displayName = displayName ?? "";
  if (emailVerified) answer.emailVerified = true;
  if (disabled !== undefined) answer.disabled = Boolean(disabled);
  return answer;
}

/** The message of an HttpsError, whichever copy of firebase-functions it is from. */
function refusal(err: unknown): string | undefined {
  const e = err as { httpErrorCode?: unknown; message?: unknown } | null;
  return e?.httpErrorCode ? String(e.message || "refused") : undefined;
}

/** The server that the Auth API calls. */
export function blockingServer(name: string, run: Blocking): Server {
  return createServer((req, res) => {
    const answer = (status: number, body: unknown) => res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(body));
    if (req.method !== "POST") {
      req.resume();
      res.setHeader("allow", "POST");
      answer(405, { error: "hooks come by POST" });
      return;
    }
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("error", () => res.destroy());
    req.on("end", async () => {
      let request: HookRequest;
      try {
        request = JSON.parse(Buffer.concat(chunks).toString()) as HookRequest;
        if (request.hook !== run.hook || typeof request.user?.uid !== "string") throw new Error(`it is for ${request.hook}`);
      } catch (err) {
        console.error(`${name}: not a request of the hook ${run.hook}: ${(err as Error).message}`);
        answer(400, { error: `${name} takes the requests of the hook ${run.hook}` });
        return;
      }
      try {
        answer(200, await run.call(request));
      } catch (err) {
        const deny = refusal(err);
        if (deny !== undefined) {
          answer(200, { deny });
          return;
        }
        console.error(`${name}: failed, so ${request.user.uid} is kept out:`, err);
        answer(500, { error: `${name} failed: its error is in the log` });
      }
    });
  });
}
