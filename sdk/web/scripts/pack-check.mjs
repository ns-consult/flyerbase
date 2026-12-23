// Pack the package as npm would publish it, install the tarball into an
// empty project, and check that it imports, its types compile, and nothing
// is missing or extra. CI runs it; so does the release workflow before it
// publishes.
import { execFileSync } from "node:child_process";
import { mkdtempSync, writeFileSync, readFileSync, readdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const pkgDir = resolve(import.meta.dirname, "..");
const pkg = JSON.parse(readFileSync(join(pkgDir, "package.json"), "utf8"));
const run = (cmd, args, cwd) => execFileSync(cmd, args, { cwd, stdio: ["ignore", "pipe", "inherit"] }).toString();
const fail = (msg) => {
  console.error(`pack-check: ${msg}`);
  process.exit(1);
};

const work = mkdtempSync(join(tmpdir(), "flyerbase-web-pack-"));
const [packed] = JSON.parse(run("npm", ["pack", "--json", "--pack-destination", work], pkgDir));
const files = packed.files.map((f) => f.path);
console.log(`${packed.filename}: ${files.length} files, ${packed.size} bytes`);

for (const want of ["package.json", "README.md", "dist/src/index.js", "dist/src/index.d.ts", "src/index.ts"]) {
  if (!files.includes(want)) fail(`the tarball lacks ${want}`);
}
for (const f of files) {
  if (f.startsWith("dist/test/") || f.startsWith("test/") || f.includes("node_modules/")) fail(`the tarball should not hold ${f}`);
}
for (const k of ["name", "version", "license", "repository", "description"]) {
  if (!pkg[k]) fail(`package.json has no ${k}`);
}
if (pkg.repository.directory !== "sdk/web") fail("repository.directory must be sdk/web, so npm links the README's relative links right");
if (Object.keys(pkg.dependencies ?? {}).length) fail("the web SDK has no runtime dependencies; keep it that way or update this check");

// A consumer project: ESM import at runtime, and the types under the
// strictest settings an app is likely to use.
const app = join(work, "app");
run("mkdir", ["-p", app]);
writeFileSync(join(app, "package.json"), JSON.stringify({ name: "consumer", private: true, type: "module" }));
run("npm", ["install", "--no-audit", "--no-fund", "--silent", join(work, packed.filename)], app);
writeFileSync(
  join(app, "run.mjs"),
  `import * as fb from "${pkg.name}";
for (const name of ["Flyerbase", "FlyerbaseError", "Timestamp", "GeoPoint", "Bytes", "filter", "or", "and", "count", "sum", "average", "fieldPath"]) {
  if (fb[name] === undefined) { console.error("missing export " + name); process.exit(1); }
}
const db = new fb.Flyerbase({ url: "http://127.0.0.1:1", token: "t" });
if (typeof db.collection("notes").doc("a").get !== "function") process.exit(1);
console.log("import ok: " + Object.keys(fb).length + " exports");
`,
);
console.log(run("node", ["run.mjs"], app).trim());

writeFileSync(
  join(app, "app.ts"),
  `import { Flyerbase, type DocumentSnapshot, type Unsubscribe } from "${pkg.name}";
const db = new Flyerbase({ url: "https://api.example.com", token: async () => "t" });
const ref = db.collection("notes").doc("n1");
export async function main(): Promise<string | undefined> {
  const { version } = await ref.create({ owner: "alice", text: "hi" });
  const snap: DocumentSnapshot = await ref.get({ minVersion: version });
  const stop: Unsubscribe = db.collection("notes").where("owner", "==", "alice").onSnapshot((s) => s.docs.length);
  stop();
  return snap.get("text") as string | undefined;
}
`,
);
writeFileSync(
  join(app, "tsconfig.json"),
  JSON.stringify({
    compilerOptions: { target: "ES2022", module: "NodeNext", moduleResolution: "NodeNext", strict: true, noEmit: true, lib: ["ES2022", "DOM"], types: [] },
    files: ["app.ts"],
  }),
);
const tsc = join(pkgDir, "node_modules", "typescript", "bin", "tsc");
run("node", [tsc, "-p", "."], app);
console.log("types ok");
console.log(`pack-check: ${pkg.name}@${pkg.version} is ready to publish (${readdirSync(work).filter((f) => f.endsWith(".tgz"))[0]})`);
