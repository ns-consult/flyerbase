// What emulate-main.js needs to run a codebase's functions beside flyerbase-emulator:
// a command for each, and the address where apps call them.

import { readFileSync } from "node:fs";
import { createServer, request, type Server } from "node:http";
import { join } from "node:path";
import type { FunctionResource } from "./codebase.js";

const quoted = (s: string): string => `'${s.replaceAll("'", `'\\''`)}'`;

/**
 * The shell command that runs a function of a codebase in folder, for the
 * emulator's -function. It leaves its port in the folder ports. What a real
 * environment sets in the codebase's .env doesn't count: the issuer and the
 * documents are the emulator's.
 */
export function commandOf(fn: FunctionResource, o: { kit: string; folder: string; ports: string; firestore: string }): string {
  const [program, ...args] = fn.spec.args as string[];
  const settings = {
    FLYERBASE_ISSUER: `"$FLYERBASE_AUTH_URL"`,
    FLYERBASE_JWKS_URL: `"$FLYERBASE_AUTH_URL/.well-known/jwks.json"`,
    FLYERBASE_AUDIENCE: `"fb-$FLYERBASE_PROJECT-$FLYERBASE_ENV"`,
    FUNCTIONS_EMULATOR: "true", // as Firebase's sets it, for code that asks
    FLYERBASE_FIRESTORE_URL: quoted(`http://${o.firestore}`),
  };
  return [
    `cd ${quoted(o.folder)}`,
    `echo "$PORT" > ${quoted(join(o.ports, fn.metadata.name))}`,
    "unset FIRESTORE_EMULATOR_HOST",
    `${Object.entries(settings).map(([k, v]) => `${k}=${v}`).join(" ")} exec ${[process.execPath, join(o.kit, program), ...args].map(quoted).join(" ")}`,
  ].join(" && ");
}

/** The functions that are called, by the name that callers know. */
export function called(functions: FunctionResource[]): Map<string, string> {
  const http = (fn: FunctionResource) => fn.spec.http as { name?: string } | undefined;
  return new Map(functions.filter((fn) => !fn.spec.trigger).map((fn) => [http(fn)?.name ?? fn.metadata.name, fn.metadata.name]));
}

/** Passes calls on to the functions, each at /{project}/{region}/{name} as with Firebase's emulator, which SDKs count on. */
export function callsServer(functions: FunctionResource[], ports: string): Server {
  const names = called(functions);
  return createServer((req, res) => {
    const [, name, rest] = /^\/[^/?]+\/[^/?]+\/([^/?]+)(.*)$/s.exec(req.url ?? "") ?? [];
    const own = names.get(name ?? "");
    const say = (status: number, text: string) => res.writeHead(status, { "content-type": "text/plain; charset=utf-8" }).end(`${text}\n`);
    if (own === undefined) return void say(404, `no function is called here. Each is at /{project}/{region}/{name}: ${[...names.keys()].join(", ")}`);
    let port: string;
    try {
      port = readFileSync(join(ports, own), "utf8").trim();
    } catch {
      return void say(503, `${name} hasn't started yet`);
    }
    const up = request({ host: "127.0.0.1", port, method: req.method, path: rest.startsWith("/") ? rest : `/${rest}`, headers: req.headers }, (r) => {
      res.writeHead(r.statusCode!, r.rawHeaders);
      r.pipe(res);
      r.on("error", () => res.destroy());
    });
    up.on("error", (err) => (res.headersSent ? res.destroy() : say(502, `${name} doesn't answer: ${err.message}`)));
    res.on("close", () => up.destroy());
    req.pipe(up);
  });
}
