// Serves all onCall and onRequest functions of an app in one process, each at
// /{name}: how an app on a shared cluster runs its functions (ADR-0025).

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { exportedFunctions } from "./codebase.js";
import { endpointOf } from "./endpoint.js";
import { callable, callServer } from "./run-callable.js";
import { requestFunction, requestServer } from "./run-request.js";

export interface AppServer {
  server: Server;
  /** The names that are served. */
  served: string[];
  /** What isn't, and why. */
  notes: string[];
}

export interface AppServerOptions {
  env: NodeJS.ProcessEnv;
  /** How long a function may take to answer, in milliseconds. */
  timeout: number;
  /** Why the app isn't there: every call gets a 500, so that the address says so and not the start of the pod. */
  broken?: string;
}

/** Where the platform asks whether the process still answers. No export can have this name. */
export const healthPath = "/.healthz";

/** A function in a group, admin.cleanUp, has the address that Firebase gives it: admin-cleanUp. */
const addressOf = (name: string): string => name.replaceAll(".", "-");

export function appServer(app: Record<string, unknown>, { env, timeout, broken }: AppServerOptions): AppServer {
  const run = new Map<string, { name: string; server: Server; secrets: string[] }>();
  const notes: string[] = [];
  for (const [name, fn] of exportedFunctions(app)) {
    const call = callable(fn);
    const request = requestFunction(fn);
    if (!call && !request) {
      notes.push(`${name} isn't made with onCall or onRequest, and only those run here`);
      continue;
    }
    const other = run.get(addressOf(name));
    if (other) {
      notes.push(`${name} has the same address as ${other.name}, which has it`);
      continue;
    }
    try {
      const server = call ? callServer(name, call, env) : requestServer(name, request!);
      run.set(addressOf(name), { name, server, secrets: secretsOf(fn) });
    } catch (err) {
      notes.push(`${name}: ${(err as Error).message}`);
    }
  }

  const server = createServer((req, res) => {
    const url = req.url ?? "/";
    if (url === healthPath) return answer(res, 200, "ok");
    const [, first, rest] = /^\/([^/?#]*)(.*)$/s.exec(url) ?? ["", "", ""];
    if (broken) return answer(res, 500, "The app's functions can't be loaded. Their log says why");
    const found = run.get(first);
    if (!found) return answer(res, 404, "There is no such function");
    const unset = found.secrets.filter((s) => env[s] === undefined);
    if (unset.length > 0) {
      // The caller can be anybody, so the names are only in the log.
      console.error(`${found.name} isn't called: not set: ${unset.join(", ")}`);
      return answer(res, 500, "This function needs a secret that isn't set");
    }
    const timer = setTimeout(() => {
      console.error(`${found.name} took longer than ${timeout / 1000} s`);
      if (res.headersSent) res.destroy();
      else answer(res, 504, "The function took too long");
    }, timeout);
    res.once("close", () => clearTimeout(timer));
    // As at the edge of an environment: the function sees the path after its name.
    req.headers["x-forwarded-prefix"] = `/functions/${first}`;
    req.url = rest.startsWith("/") ? rest : `/${rest}`;
    found.server.emit("request", req as IncomingMessage, res);
  });
  return { server, served: [...run.keys()].sort(), notes };
}

function secretsOf(fn: unknown): string[] {
  const list = endpointOf(fn)?.secretEnvironmentVariables;
  return Array.isArray(list) ? list.map((s) => String((s as { key?: unknown }).key)) : [];
}

/** An error in the form that Firebase's client SDK reads. */
function answer(res: ServerResponse, code: number, message: string): void {
  if (res.writableEnded) return;
  res.writeHead(code, { "content-type": "application/json; charset=utf-8", "cache-control": "no-store" });
  res.end(code === 200 ? "{}" : JSON.stringify({ error: { message, status: code === 404 ? "NOT_FOUND" : code === 504 ? "DEADLINE_EXCEEDED" : "INTERNAL" } }));
}
