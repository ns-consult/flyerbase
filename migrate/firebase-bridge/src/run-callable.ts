// Serves a function made with onCall of firebase-functions/v2/https to the
// Firebase client SDK, as it is. firebase-functions does the protocol, the
// function's cors and its errors. It can't check a token of Flyerbase, so this
// does that first, and lets firebase-functions only read those that are good.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { createRequire } from "node:module";
import { endpointOf } from "./endpoint.js";
import { appCheckTokenCheck, BadToken, firebaseTokenCheck, issuerOf, NoKeys, tokenCheck } from "./id-token.js";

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

/** A token that isn't checked here would be taken unchecked, so the function doesn't get it. */
const appCheckHeader = "x-firebase-appcheck";

/** Headers that the function never gets: the Firebase emulator's way to say who calls. */
const dropped = ["x-callable-context-auth", "x-original-auth"];

type Check = (token: string) => Promise<void>;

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

/** The export, if it is an onCall function. */
export function callable(exported: unknown): Callable | undefined {
  return endpointOf(exported)?.callableTrigger ? (exported as Callable) : undefined;
}

/** The server that runs an onCall function. Throws an error that says what is missing in the environment. */
export function callServer(name: string, fn: Callable, env: NodeJS.ProcessEnv): Server {
  const { FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience, FLYERBASE_JWKS_URL: jwksUrl } = env;
  const missing = Object.entries({ FLYERBASE_ISSUER: issuer, FLYERBASE_AUDIENCE: audience }).filter(([, v]) => !v);
  if (!issuer || !audience) throw new Error(`${name} is an onCall function, which needs ${missing.map(([k]) => k).join(" and ")} to check its callers' tokens`);
  const made = (variable: string, make: () => Check): Check => {
    try {
      return make();
    } catch {
      throw new Error(`${variable} is not an address`);
    }
  };
  const ours = made(jwksUrl ? "FLYERBASE_JWKS_URL" : "FLYERBASE_ISSUER", () => tokenCheck({ issuer, audience, jwksUrl }));
  const { FLYERBASE_FIREBASE_PROJECT: project, FLYERBASE_FIREBASE_APP_CHECK: number } = env;
  if (number && !/^[0-9]+$/.test(number)) throw new Error("FLYERBASE_FIREBASE_APP_CHECK is the Firebase project's number, not its id");
  const firebases = project ? made("FLYERBASE_FIREBASE_JWKS_URL", () => firebaseTokenCheck(project, env.FLYERBASE_FIREBASE_JWKS_URL)) : undefined;
  const appCheck = number ? made("FLYERBASE_FIREBASE_APP_CHECK_JWKS_URL", () => appCheckTokenCheck(number, env.FLYERBASE_FIREBASE_APP_CHECK_JWKS_URL)) : undefined;
  let said = false; // that App Check tokens aren't checked
  // Each check insists on its own issuer, so what the token says of it only picks the check.
  const check: Check = async (token) => {
    if (!String(issuerOf(token)).startsWith("https://securetoken.google.com/") || issuerOf(token) === issuer) return ours(token);
    if (!firebases) throw new BadToken("it is from Firebase Authentication, which needs FLYERBASE_FIREBASE_PROJECT");
    return firebases(token);
  };

  // The express of firebase-functions, whose request the function expects.
  const express = createRequire(createRequire(import.meta.url).resolve("firebase-functions/v2/https"))("express") as Express;
  const json = express.json({ limit: maxBody, verify: (req, _res, body) => void (req.rawBody = body) });
  const app = express();
  app.disable("x-powered-by");
  app.disable("etag");
  app.set("trust proxy", true); // as in Firebase: rawRequest.ip is the caller's
  app.use(async (req, res) => {
    try {
      drop(req, dropped);
      const badBody = await new Promise<unknown>((resolve) => void json(req, res, resolve));
      if (req.method !== "OPTIONS") {
        const no = await refusal(name, req, check);
        if (no) return await refuse(fn, req, res, ...no);
      }
      // Nothing is looked at in a preflight, which has no token of its own.
      if (req.method === "OPTIONS" || !appCheck) {
        if (!said && req.headers[appCheckHeader] !== undefined && req.method !== "OPTIONS") {
          said = true;
          console.warn(`${name}: App Check tokens aren't checked, so the function doesn't see them: FLYERBASE_FIREBASE_APP_CHECK, the Firebase project's number, isn't set`);
        }
        drop(req, [appCheckHeader]);
      } else await checkApp(name, req, appCheck);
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

/**
 * Leaves an App Check token only if it is good. Without one firebase-functions
 * refuses the call if the function has enforceAppCheck, and else calls it
 * without request.app, which is what Cloud Functions does with a bad one.
 */
async function checkApp(name: string, req: Request, check: Check): Promise<void> {
  const token = req.headers[appCheckHeader];
  if (token === undefined) return;
  try {
    await check(String(token));
  } catch (err) {
    if (!(err instanceof BadToken || err instanceof NoKeys)) throw err;
    console.warn(`${name}: goes on without the App Check token: ${err.message}`);
    drop(req, [appCheckHeader]);
  }
}

function drop(req: Request, names: string[]): void {
  for (const h of names) delete req.headers[h];
  req.rawHeaders = req.rawHeaders.filter((_, i, all) => !names.includes(all[i - (i % 2)].toLowerCase()));
}

/** Why the function isn't called: undefined without a token, and with a good one. */
async function refusal(name: string, req: Request, check: Check): Promise<[number, string, string] | undefined> {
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
