// The folder of an app's functions, as the Environment controller hands it over: a JSON
// object of the files' texts by name, packed with gzip (spec.app.functions.files).

import { existsSync, mkdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join, posix } from "node:path";
import { parseEnv } from "node:util";
import { gunzipSync } from "node:zlib";

/** What the files may have when they are unpacked, as for the controller. */
const maxOutputLength = 8 << 20;

/** What an app's code finds without having it: this kit's own. */
const provided = ["firebase-functions", "firebase-admin"];

/** The file with those of the npm packages that the code uses, by their names in node_modules. flyerbase deploy writes it. */
const packages = "npm-packages.json";

/** Unpacks the files into a folder and gives the variables of .env and .env.{environment}. */
export function unpack(packed: Buffer, dir: string, environment = ""): Record<string, string> {
  const files = JSON.parse(gunzipSync(packed, { maxOutputLength }).toString("utf8")) as Record<string, string>;
  write(files, dir);
  if (files[packages]) write(JSON.parse(files[packages]) as Record<string, string>, join(dir, "node_modules"));
  const require = createRequire(import.meta.url);
  for (const name of provided) {
    let at = dirname(require.resolve(name));
    while (!at.endsWith(`node_modules/${name}`)) at = dirname(at);
    mkdirSync(join(dir, "node_modules"), { recursive: true });
    rmSync(join(dir, "node_modules", name), { recursive: true, force: true });
    symlinkSync(at, join(dir, "node_modules", name));
  }
  const out: Record<string, string> = {};
  for (const name of [".env", ...(environment ? [`.env.${environment}`] : [])]) Object.assign(out, parseEnv(files[name] ?? ""));
  return out;
}

function write(files: Record<string, string>, dir: string): void {
  for (const [name, text] of Object.entries(files)) {
    if (posix.normalize(name) !== name || name.startsWith("/") || name.startsWith("..")) throw new Error(`${name} can't be the name of a file`);
    const file = join(dir, name);
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, text);
  }
}

/** The module that exports the functions: what package.json names, or index.js, index.mjs or index.ts. */
export function entryOf(dir: string): string {
  const pkg = join(dir, "package.json");
  const main = existsSync(pkg) ? (JSON.parse(readFileSync(pkg, "utf8")) as { main?: unknown }).main : undefined;
  for (const name of [...(typeof main === "string" ? [main] : []), "index.js", "index.mjs", "index.ts"]) {
    if (existsSync(join(dir, name))) return join(dir, name);
  }
  throw new Error("there is no index.js, and package.json names no other file as its main");
}
