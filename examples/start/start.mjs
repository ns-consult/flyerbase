// Starts the app: builds flyerbase-emulator and the web SDK from a Flyerbase
// checkout the first time, runs the emulator with ./rules and serves ./app.
// It needs Go and Node 22. Outside this folder and the checkout it only fills caches:
// Go's, npm's, and one with the emulator's Postgres.
import { spawn, spawnSync } from "node:child_process";
import { createServer } from "node:http";
import { appendFileSync, existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, extname, join, normalize, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const state = join(here, ".flyerbase");
const fail = (why) => {
  console.error(why);
  process.exit(1);
};

const repo = [process.env.FLYERBASE_REPO, join(here, "../flyerbase"), join(here, "../..")]
  .filter(Boolean).map((p) => resolve(p)).find((p) => existsSync(join(p, "cmd/flyerbase-emulator")));
if (!repo) fail("No Flyerbase checkout beside this folder. Clone it there, or set FLYERBASE_REPO to its path.");
if (Number(process.versions.node.split(".")[0]) < 22) fail(`Node 22 or newer is needed; this is ${process.version}.`);
if (spawnSync("go", ["version"]).status !== 0) fail("Go is needed (any version from 1.21): https://go.dev/dl/");
if (process.getuid?.() === 0 && !process.env.FLYERBASE_EMULATOR_PG)
  fail("Run this as a normal user: the database inside the emulator refuses to run as root.");

const run = (cmd, args, cwd) => {
  const r = spawnSync(cmd, args, { cwd, stdio: ["ignore", "ignore", "inherit"], shell: process.platform === "win32" });
  if (r.status !== 0) fail(`${cmd} ${args.join(" ")} failed in ${cwd}`);
};
mkdirSync(state, { recursive: true });
const emulator = join(state, "flyerbase-emulator");
console.log("Building Flyerbase (about a minute the first time, seconds after that)...");
run("go", ["build", "-o", emulator, "./cmd/flyerbase-emulator"], repo);
const sdk = join(repo, "sdk/web");
if (!existsSync(join(sdk, "dist/src/index.js"))) {
  run("npm", ["ci", "--silent"], sdk);
  run("npm", ["run", "build", "--silent"], sdk);
}

// The emulator prints its address first. It keeps the app's data in .flyerbase/data.
const boot = () => spawn(emulator, ["-addr", "127.0.0.1:0", "-rules", join(here, "rules"), "-types", "items=Item",
  "-data", join(state, "data")], { stdio: ["ignore", "pipe", "pipe"] });
const logFile = join(state, "log");
writeFileSync(logFile, "");
const stopped = () => `Flyerbase stopped:\n${readFileSync(logFile, "utf8").slice(-4000)}`;
const ready = (db) => new Promise((ok) => {
  let out = "";
  db.stderr.on("data", (b) => appendFileSync(logFile, b));
  db.stdout.on("data", (b) => {
    out += b;
    if (out.includes("\n")) ok(out.split("\n")[0]);
  });
  db.on("close", () => ok(""));
});
let db, url;
for (let left = 8; !url; left--) {
  db = boot();
  url = await ready(db);
  if (url) break;
  // The first start downloads a small Postgres, and that is sometimes refused for a minute or two.
  if (left <= 1 || !readFileSync(logFile, "utf8").includes("couldn't download it")) fail(stopped());
  console.log("The database download was refused. Trying again in 20 seconds...");
  await new Promise((r) => setTimeout(r, 20_000));
  writeFileSync(logFile, "");
}
db.on("exit", () => fail(stopped()));

const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".json": "application/json" };
const server = createServer((req, res) => {
  const path = decodeURIComponent(new URL(req.url, "http://localhost").pathname);
  if (path === "/config.json") return res.setHeader("Content-Type", "application/json").end(JSON.stringify({ url }));
  const [root, rest] = path.startsWith("/sdk/") ? [join(sdk, "dist/src"), path.slice(4)] : [join(here, "app"), path === "/" ? "/index.html" : path];
  const file = normalize(join(root, rest));
  if (!file.startsWith(root + sep) || !existsSync(file) || !extname(file)) return res.writeHead(404).end("not found");
  res.writeHead(200, { "Content-Type": types[extname(file)] ?? "application/octet-stream", "Cache-Control": "no-store" }).end(readFileSync(file));
});
const listen = (port) => new Promise((ok, no) => server.once("error", no).listen(port, "127.0.0.1", ok));
await listen(4400).catch(() => listen(0));
const app = `http://127.0.0.1:${server.address().port}`;
writeFileSync(join(state, "url"), url);

const stop = () => {
  rmSync(join(state, "url"), { force: true });
  db.removeAllListeners("exit").on("exit", () => process.exit(0)).kill("SIGINT");
};
process.on("SIGINT", stop).on("SIGTERM", stop);
console.log(`Ready. Open both, side by side:\n  ${app}/?me=you\n  ${app}/?me=friend`);
