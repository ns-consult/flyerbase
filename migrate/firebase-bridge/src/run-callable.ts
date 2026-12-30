// Serves a function made with onCall of firebase-functions/v2/https to the
// Firebase client SDK, as it is. firebase-functions does the protocol, the
// function's cors and its errors. It can't check a token of Flyerbase, so this
// does that first, and lets firebase-functions only read those that are good.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { createRequire } from "node:module";
import { BadToken, NoKeys, tokenCheck } from "./id-token.js";

/** The request and the answer of express, as far as this reads them. */
interface Request extends IncomingMessage {
  body?: unknown;
  rawBody?: Buffer;
}
interface Response extends ServerResponse {
  status(code: number): this;
  send(body: unknown): this;
}
type Handler = (req: Request, res: Response, next: (err?: unknown) => void) => unknown;
interface Express {
  (): ((req: IncomingMessage, res: ServerResponse) => void) & { use(h: Handler): void; disable(name: string): void; set(name: string, value: unknown): void };
  json(options: { limit: string; verify(req: Request, res: unknown, body: Buffer): void }): Handler;
}

export type Callable = (req: Request, res: Response) => Promise<unknown>;

/** What Firebase allows. */
const maxBody = "10mb";

/**
 * Headers that the function never gets. An App Check token would be taken
 * unchecked. The others are the Firebase emulator's way to say who calls.
 */
const dropped = ["x-firebase-appcheck", "x-callable-context-auth", "x-original-auth"];

/**
 * Has firebase-functions read tokens without a check of its own, as in the
 * Firebase emulator. It looks at the first of these when it is loaded, so this
 * comes before the app. Every token has been checked here before it gets one.
 * The returned function takes it back, for an app whose function isn't an onCall one.
 */
export function readCheckedTokens(): () => void {
  const before = { FIREBASE_DEBUG_MODE: process.env.FIREBASE_DEBUG_MODE, FIREBASE_DEBUG_FEATURES: process.env.FIREBASE_DEBUG_FEATURES };
  process.env.FIREBASE_DEBUG_MODE = "true";
  process.env.FIREBASE_DEBUG_FEATURES = JSON.stringify({ skipTokenVerification: true });
  return () => {
    for (const [k, v] of Object.entries(before)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  };
}

/** The export, if it is an onCall function of firebase-functions/v2/https. */
export function callable(exported: unknown): Callable | undefined {
  const endpoint = typeof exported === "function" ? (exported as { __endpoint?: { platform?: string; callableTrigger?: unknown } }).__endpoint : undefined;
  return endpoint?.platform === "gcfv2" && endpoint.callableTrigger ? (exported as Callable) : undefined;
}

/** The server that runs an onCall function. Throws an error that says what is missing in the environment. */
export function callServer(name: string, fn: Callable, env: NodeJS.ProcessEnv): Server {
  const { FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience, FLYERBASE_JWKS_URL: jwksUrl } = env;
  const missing = Object.entries({ FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience }).filter(([, v]) => !v);
  if (!issuer || !audience) throw new Error(`${name} is an onCall function, which needs ${missing.map(([k]) => k).join(" and ")} to check its callers' tokens`);
  let check: ReturnType<typeof tokenCheck>;
  try {
    check = tokenCheck({ issuer, audience, jwksUrl });
  } catch {
    throw new Error(`${jwksUrl ? "FLYERBASE_JWKS_URL" : "FLYERBASE_ISSUER"} is not an address`);
  }

  // The express of firebase-functions, whose request the function expects.
  const express = createRequire(createRequire(import.meta.url).resolve("firebase-functions/v2/https"))("express") as Express;
  const json = express.json({ limit: maxBody, verify: (req, _res, body) => void (req.rawBody = body) });
  const app = express();
  app.disable("x-powered-by");
  app.disable("etag");
  app.set("trust proxy", true); // as in Firebase: rawRequest.ip is the caller's
  app.use(async (req, res) => {
    try {
      drop(req);
      const badBody = await new Promise<unknown>((resolve) => void json(req, res, resolve));
      if (req.method !== "OPTIONS") {
        const no = await refusal(name, req, check);
        if (no) return await refuse(fn, req, res, ...no);
      }
      if (badBody) {
        const tooLarge = (badBody as { status?: number }).status === 413;
        return await refuse(fn, req, res, tooLarge ? 413 : 400, "INVALID_ARGUMENT", tooLarge ? `The request has more than ${maxBody}` : "Bad Request");
      }
      await fn(req, res);
    } catch (err) {
      console.error(`${name} failed:`, err);
      if (res.headersSent) res.destroy();
      else res.status(500).send({ error: { message: "INTERNAL", status: "INTERNAL" } });
    }
  });
  return createServer(app);
}

function drop(req: Request): void {
  for (const h of dropped) delete req.headers[h];
  req.rawHeaders = req.rawHeaders.filter((_, i, all) => !dropped.includes(all[i - (i % 2)].toLowerCase()));
}

/** Why the function isn't called: undefined without a token, and with a good one. */
async function refusal(name: string, req: Request, check: (token: string) => Promise<void>): Promise<[number, string, string] | undefined> {
  const authorization = req.headers.authorization;
  if (!authorization) return undefined;
  try {
    const token = /^Bearer (.*)$/i.exec(authorization)?.[1]; // as firebase-functions reads it
    if (token === undefined) throw new BadToken("the Authorization header has no Bearer token");
    await check(token);
    return undefined;
  } catch (err) {
    if (err instanceof BadToken) {
      console.warn(`${name}: a token refused: ${err.message}`);
      return [401, "UNAUTHENTICATED", "Unauthenticated"];
    }
    if (err instanceof NoKeys) {
      console.error(`${name}: a token can't be checked: ${err.message}`);
      return [503, "UNAVAILABLE", "The caller's token can't be checked now"];
    }
    throw err;
  }
}

/**
 * Refuses a request, with the CORS headers that the function gives. Only the
 * function knows those, so it gets the request with an Authorization header that
 * firebase-functions always refuses before it calls the app's code. What it
 * answers is replaced.
 */
async function refuse(fn: Callable, req: Request, res: Response, code: number, status: string, message: string): Promise<void> {
  const { write, end } = res;
  const streams = req.headers.accept === "text/event-stream";
  req.headers.authorization = "refused";
  req.body = { data: null };
  const answer = () => {
    res.write = write;
    res.end = end;
    const body = JSON.stringify({ error: { message, status } });
    res.statusCode = code;
    res.setHeader("content-type", streams ? "text/event-stream" : "application/json; charset=utf-8");
    res.removeHeader("content-length");
    res.end(streams ? `data: ${body}\n\n` : body);
    return res;
  };
  res.write = () => true;
  res.end = answer;
  await fn(req, res);
}

/** Keeps tokens out of the log, also where an error that the app's code throws has one in it. */
export function hideTokens(streams: NodeJS.WriteStream[] = [process.stdout, process.stderr]): void {
  for (const s of streams) {
    const write = s.write.bind(s) as (chunk: unknown, ...rest: unknown[]) => boolean;
    s.write = ((chunk: unknown, ...rest: unknown[]) =>
      write(typeof chunk === "string" ? chunk.replace(/\beyJ[\w-]+\.[\w-]+\.[\w-]*/g, "[token]") : chunk, ...rest)) as typeof s.write;
  }
}
