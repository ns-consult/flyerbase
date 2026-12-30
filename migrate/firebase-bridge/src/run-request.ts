// Runs a function made with onRequest of firebase-functions/v2/https as it is:
// the function gets each request with the body read as Cloud Functions reads it.

import { createServer, type RequestListener, type Server } from "node:http";
import { createRequire } from "node:module";

type Next = (err?: unknown) => void;
interface Request {
  rawBody?: Buffer;
}
interface Response {
  headersSent: boolean;
  destroy(): void;
  status(code: number): { send(body: string): void };
}
type Handler = (req: Request, res: Response, next: Next) => unknown;
interface Parser {
  type?: string | ((req: Request) => boolean);
  limit: string;
  extended?: boolean;
  verify(req: Request, res: unknown, body: Buffer): void;
}
interface Express {
  (): RequestListener & { use(h: Handler | ErrorHandler): void; disable(name: string): void; set(name: string, value: unknown): void };
  json(o: Parser): Handler;
  text(o: Parser): Handler;
  urlencoded(o: Parser): Handler;
  raw(o: Parser): Handler;
}
type ErrorHandler = (err: { status?: number; message?: string }, req: Request, res: Response, next: Next) => void;

export type RequestFunction = (req: unknown, res: unknown) => unknown;

/** What Cloud Functions allows. */
const limit = "32mb";

/** The export, if it is an onRequest function of firebase-functions/v2/https. */
export function requestFunction(exported: unknown): RequestFunction | undefined {
  const endpoint = typeof exported === "function" ? (exported as { __endpoint?: { platform?: string; httpsTrigger?: unknown } }).__endpoint : undefined;
  return endpoint?.platform === "gcfv2" && endpoint.httpsTrigger ? (exported as RequestFunction) : undefined;
}

/** The server that runs an onRequest function. */
export function requestServer(name: string, fn: RequestFunction): Server {
  // The express of firebase-functions, whose request the function expects.
  const express = createRequire(createRequire(import.meta.url).resolve("firebase-functions/v2/https"))("express") as Express;
  const app = express();
  const verify = (req: Request, _res: unknown, body: Buffer) => void (req.rawBody = body);
  app.disable("x-powered-by");
  app.set("trust proxy", true); // req.ip is the caller's
  app.use(express.json({ limit, verify }));
  app.use(express.json({ type: "application/*+json", limit, verify }));
  app.use(express.text({ limit, verify }));
  app.use(express.urlencoded({ extended: true, limit, verify }));
  // Whatever else it is, the function gets it as bytes.
  app.use(express.raw({ type: () => true, limit, verify }));
  app.use(async (req: Request, res: Response) => {
    try {
      await fn(req, res);
    } catch (err) {
      console.error(`${name} failed:`, err);
      if (res.headersSent) res.destroy();
      else res.status(500).send("Internal Server Error");
    }
  });
  // A body that can't be read. Express knows it by its four parameters.
  app.use((err: { status?: number; message?: string }, _req: Request, res: Response, _next: Next) => {
    res.status(err.status ?? 400).send(err.status === 413 ? "Payload Too Large" : "Bad Request");
  });
  return createServer(app);
}
