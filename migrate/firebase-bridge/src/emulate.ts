// What emulate-main.js needs to run a codebase's functions beside flyerbase-emulator:
// a command for each, and the address where apps call them.

import { readdirSync, readFileSync, watch, writeFileSync, type FSWatcher } from "node:fs";
import { createServer, request, type Server } from "node:http";
import { join, sep } from "node:path";
import type { FunctionResource } from "./codebase.js";

const quoted = (s: string): string => `'${s.replaceAll("'", `'\\''`)}'`;

/**
 * The shell command that runs a function of a codebase in folder, for the
 * emulator's -function. It leaves its port in the folder ports, and the shell's
 * number, which starts the program again at a SIGHUP. What a real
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
    // Google's libraries look for a cloud machine's metadata server first, which takes seconds where there is none.
    METADATA_SERVER_DETECTION: '"${METADATA_SERVER_DETECTION:-none}"',
  };
  const own = join(o.ports, fn.metadata.name);
  return `cd ${quoted(o.folder)} || exit 1
unset FIRESTORE_EMULATOR_HOST
trap 'again=1; kill $c 2>/dev/null' HUP
trap 'kill $c 2>/dev/null; wait $c 2>/dev/null; exit 0' INT TERM
echo "$PORT" > ${quoted(own)}
echo $$ > ${quoted(`${own}.pid`)}
while :; do
  again=
  ${Object.entries(settings).map(([k, v]) => `${k}=${v}`).join(" ")} ${[process.execPath, join(o.kit, program), ...args].map(quoted).join(" ")} &
  c=$!
  while kill -0 $c 2>/dev/null; do wait $c 2>/dev/null; s=$?; done # a signal ends a wait too
  [ -n "$again" ] && continue
  [ -e ${quoted(join(o.ports, ready))} ] || exit $s
  echo "ended ($s). It starts again when the code changes"
  while [ -z "$again" ]; do sleep 1 & wait $!; done
done`;
}

/** A file in the folder ports, there once every function has started. No function has this name. */
const ready = ".ready";

/** Starts every function again after code in folder has changed, from now on. */
export function startAgainOnChange(functions: FunctionResource[], folder: string, ports: string, say: (text: string) => void): { close(): void } {
  writeFileSync(join(ports, ready), "");
  return watchCode(folder, (file) => {
    say(`${file} has changed: the functions start again`);
    for (const { metadata } of functions) {
      try {
        process.kill(Number(readFileSync(join(ports, `${metadata.name}.pid`), "utf8")), "SIGHUP");
      } catch {
        // The emulator is ending it just now.
      }
    }
  });
}

/** Calls changed once code in folder has changed and then been left alone for a moment, as after a whole build. */
export function watchCode(folder: string, changed: (file: string) => void): { close(): void } {
  const watched = new Map<string, FSWatcher>();
  let timer: NodeJS.Timeout | undefined;
  const soon = (file: string) => {
    clearTimeout(timer);
    timer = setTimeout(() => changed(file), 300);
  };
  // A folder that was made anew, as by a build that cleans up first, needs a new watcher.
  const drop = (dir: string) => {
    for (const [d, w] of watched) {
      if (d !== dir && !d.startsWith(dir + sep)) continue;
      w.close();
      watched.delete(d);
    }
  };
  // Folder by folder, since watching all at once would take node_modules too.
  const add = (dir: string, isNew: boolean) => {
    drop(dir);
    try {
      const w = watch(dir, (_event, name) => {
        if (!name) return;
        if (/\.([cm]?js|json)$/.test(name)) soon(join(dir, name));
        else if (folderToWatch(name)) add(join(dir, name), true);
      });
      w.on("error", () => drop(dir));
      watched.set(dir, w);
      for (const e of readdirSync(dir, { withFileTypes: true })) {
        if (e.isDirectory() && folderToWatch(e.name)) add(join(dir, e.name), isNew);
        else if (isNew && /\.([cm]?js|json)$/.test(e.name)) soon(join(dir, e.name));
      }
    } catch {
      // It isn't a folder, or is gone again.
      drop(dir);
    }
  };
  add(folder, false);
  return {
    close() {
      clearTimeout(timer);
      for (const w of watched.values()) w.close();
    },
  };
}

const folderToWatch = (name: string): boolean => name !== "node_modules" && !name.startsWith(".");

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
