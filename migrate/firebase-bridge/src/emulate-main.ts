// Runs a whole Firebase functions codebase on this computer, beside flyerbase-emulator:
//
//   node dist/src/emulate-main.js ./functions -- -rules rules -types orders=Order
//
// See README.md, "Try a whole codebase on your computer".

import { spawn, spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import { parseArgs, parseEnv } from "node:util";
import type { FunctionResource } from "./codebase.js";
import { called, callsServer, commandOf, startAgainOnChange } from "./emulate.js";
import { moduleFile } from "./load-app.js";

const usage = `usage: node dist/src/emulate-main.js <folder> [flags] -- <flags of flyerbase-emulator>

  --environment NAME   read .env.NAME after .env (default local)
  --bucket FROM=TO     Flyerbase's bucket for one that the code names; can be given again
  --leave-out EXPORT   don't run this export; can be given again
  --calls ADDRESS      where apps call the functions (default 127.0.0.1:5001)
  --firestore ADDRESS  where the documents are for Firebase's SDKs (default 127.0.0.1:8080)
  --auth ADDRESS       where the Auth API is (default 127.0.0.1:8099)
  --emulator PROGRAM   default $FLYERBASE_EMULATOR, or flyerbase-emulator

The emulator needs at least its -rules: see docs/local-stack.md.`;

function stop(message: string): never {
  console.error(message);
  process.exit(1);
}

const args = (() => {
  try {
    return parseArgs({
      allowPositionals: true,
      options: {
        environment: { type: "string", default: "local" }, bucket: { type: "string", multiple: true }, "leave-out": { type: "string", multiple: true },
        calls: { type: "string", default: "127.0.0.1:5001" }, firestore: { type: "string", default: "127.0.0.1:8080" }, auth: { type: "string", default: "127.0.0.1:8099" },
        emulator: { type: "string", default: process.env.FLYERBASE_EMULATOR || "flyerbase-emulator" },
      },
    });
  } catch (err) {
    return stop(`${(err as Error).message}\n${usage}`);
  }
})();
const { values, positionals } = args;
const [path, ...flags] = positionals;
if (!path) stop(usage);
const ours = flags.find((f) => /^--?(functions?|firestore|auth)(=|$)/.test(f));
if (ours) stop(`${ours} can't be among the emulator's flags: this program sets it\n${usage}`);
const calls = /^(.+):(\d+)$/.exec(values.calls);
if (!calls) stop(`--calls ${values.calls}: want HOST:PORT`);
const app = resolve(path);
if (!existsSync(app)) stop(`there is no ${path}`);
const folder = statSync(app).isDirectory() ? app : dirname(moduleFile(app));

// In a process of its own, so that no code of the app runs in this one.
const kit = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const made = spawnSync(
  process.execPath,
  [
    join(kit, "dist/src/codebase-main.js"), app, "--image", "local", "--app", app, "--environment", values.environment, "--json",
    ...(values.bucket ?? []).flatMap((b) => ["--bucket", b]), ...(values["leave-out"] ?? []).flatMap((e) => ["--leave-out", e]),
  ],
  { encoding: "utf8", maxBuffer: 64 << 20 },
);
// Its notes are about a cluster.
process.stderr.write(made.stderr.split(/(?<=\n)/).filter((line) => !line.startsWith("note: ")).join(""));
if (made.status !== 0) process.exit(1);
const functions = JSON.parse(made.stdout) as FunctionResource[];

const work = mkdtempSync(join(tmpdir(), "flyerbase-functions-"));
process.on("exit", () => rmSync(work, { recursive: true, force: true }));
const ports = join(work, "ports");
mkdirSync(ports);
const files = join(work, "functions.yaml");
writeFileSync(files, functions.map((f) => `---\n${JSON.stringify(f)}\n`).join("")); // JSON is YAML
const secrets = join(folder, ".secret.local");

const server = callsServer(functions, ports);
server.on("error", (err) => stop(`can't take calls at ${values.calls}: ${err.message}`));
server.listen(Number(calls[2]), calls[1], () => {
  const child = spawn(
    values.emulator,
    [
      ...flags, "-auth", values.auth, "-firestore", values.firestore, "-functions", files,
      ...functions.flatMap((f) => ["-function", `${f.metadata.name}=${commandOf(f, { kit, folder, ports, firestore: values.firestore })}`]),
    ],
    { stdio: ["ignore", "pipe", "inherit"], env: { ...(existsSync(secrets) ? parseEnv(readFileSync(secrets, "utf8")) : {}), ...process.env } },
  );
  child.on("error", (err) => stop(`can't start ${values.emulator}: ${err.message}. Name it with --emulator`));
  createInterface({ input: child.stdout }).on("line", (line) => {
    if (line.startsWith("ready:")) {
      const names = [...called(functions).keys()];
      if (names.length > 0) console.log(`calls: http://${calls[1]}:${(server.address() as AddressInfo).port}/{project}/{region}/{name} for ${names.join(", ")}`);
      console.log(`documents for Firebase's SDKs: ${values.firestore}`);
      startAgainOnChange(functions, folder, ports, (text) => console.error(text));
    }
    console.log(line);
  });
  for (const signal of ["SIGINT", "SIGTERM"] as const) process.on(signal, () => child.kill(signal));
  child.on("close", (code) => process.exit(code ?? 1));
});
