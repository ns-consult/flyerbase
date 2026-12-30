// Packs the kit and the web SDK that it needs into two files that a Cloud
// Functions codebase installs (README.md, "Install the kit"):
//
//   node scripts/pack.mjs ~/acme/functions/vendor
//
// In the repository the kit finds the SDK by a path. The packed kit asks for the
// SDK's version instead, which the file beside it has. With --check it also
// installs both into an empty codebase, loads its triggers, and compiles it.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const check = process.argv.includes("--check");
const target = process.argv.slice(2).find((a) => !a.startsWith("--"));
if (!target) {
  console.error("usage: node scripts/pack.mjs [--check] DIRECTORY");
  process.exit(2);
}
const kitDir = resolve(import.meta.dirname, "..");
const sdkDir = resolve(kitDir, "../../sdk/web");
const out = resolve(target);
mkdirSync(out, { recursive: true });
const work = mkdtempSync(join(tmpdir(), "firebase-bridge-pack-"));
const run = (cmd, args, cwd) => execFileSync(cmd, args, { cwd, stdio: ["ignore", "pipe", "inherit"] }).toString();
const pack = (dir, to) => JSON.parse(run("npm", ["pack", "--json", "--pack-destination", to], dir))[0];
const json = (file) => JSON.parse(readFileSync(file, "utf8"));
const fail = (msg) => {
  console.error(`pack: ${msg}`);
  process.exit(1);
};

try {
  const sdk = pack(sdkDir, out);
  const draft = pack(kitDir, work);
  run("tar", ["-xzf", join(work, draft.filename), "-C", work], work);
  const manifest = join(work, "package", "package.json");
  const pkg = json(manifest);
  pkg.dependencies["@flyerbase/web"] = json(join(sdkDir, "package.json")).version;
  delete pkg.scripts; // it is built, and has no sources to build from
  delete pkg.devDependencies;
  writeFileSync(manifest, `${JSON.stringify(pkg, null, 2)}\n`);
  const kit = pack(join(work, "package"), out);
  const files = kit.files.map((f) => f.path);
  for (const want of ["README.md", "dist/src/index.js", "dist/src/index.d.ts", "dist/src/functions.js", "dist/src/functions.d.ts"]) {
    if (!files.includes(want)) fail(`the kit lacks ${want}`);
  }
  const extra = files.find((f) => /^(dist\/)?(test|examples)\//.test(f) || f.includes("node_modules/"));
  if (extra) fail(`the kit should not hold ${extra}`);
  if (check) tryOut(sdk.filename, kit.filename);
  console.log(`${join(out, sdk.filename)}\n${join(out, kit.filename)}`);
} finally {
  rmSync(work, { recursive: true, force: true });
}

/** Installs the files as README.md says, in a codebase with the example's triggers. */
function tryOut(sdk, kit) {
  const app = join(work, "functions");
  mkdirSync(app);
  const { "firebase-admin": admin, "firebase-functions": functions } = json(join(kitDir, "package.json")).dependencies;
  writeFileSync(join(app, "package.json"), JSON.stringify({
    name: "functions", private: true, type: "module", main: "index.js",
    dependencies: {
      "@flyerbase/web": `file:${join(out, sdk)}`, "@flyerbase/firebase-bridge": `file:${join(out, kit)}`,
      "firebase-admin": admin, "firebase-functions": functions,
    },
  }));
  writeFileSync(join(app, "index.ts"), readFileSync(join(kitDir, "examples", "index.ts")));
  writeFileSync(join(app, "tsconfig.json"), JSON.stringify({
    compilerOptions: { target: "ES2022", module: "NodeNext", moduleResolution: "NodeNext", strict: true, skipLibCheck: true, lib: ["ES2022", "DOM", "DOM.Iterable"], types: ["node"], typeRoots: [join(kitDir, "node_modules", "@types")] },
    files: ["index.ts"],
  }));
  run("npm", ["install", "--no-audit", "--no-fund", "--silent"], app);
  const copies = run("find", ["node_modules", "-type", "d", "-path", "*@flyerbase/web"], app).trim().split("\n");
  if (copies.length !== 1) fail(`the web SDK is installed ${copies.length} times: ${copies.join(", ")}`);
  run("node", [join(kitDir, "node_modules", "typescript", "bin", "tsc"), "-p", "."], app);
  writeFileSync(join(app, "list.mjs"), `
    process.env.FIREBASE_CONFIG = JSON.stringify({ projectId: "demo", storageBucket: "demo.appspot.com" });
    process.env.FLYERBASE_AUTH_URL = "https://auth.example.com";
    const names = [];
    const walk = (o, at) => { for (const [k, v] of Object.entries(o)) v.__endpoint ? names.push([...at, k].join("-")) : walk(v, [...at, k]); };
    walk(await import("./index.js"), []);
    console.log(names.sort().join(" "));`);
  const names = run("node", ["list.mjs"], app).trim();
  if (!names.includes("mirror-posts_comments")) fail(`the codebase's functions are ${names}`);
  console.log(`installed; its functions: ${names}`);
}
