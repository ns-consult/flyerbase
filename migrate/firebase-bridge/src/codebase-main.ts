// Writes a Function resource for each function of a Firebase codebase:
//
//   node dist/src/codebase-main.js ./functions --image ghcr.io/acme/functions@sha256:... > functions.yaml
//   node dist/src/codebase-main.js ./functions --git https://github.com/acme/app --revision 3f2c1e0 --path functions > functions.yaml
//
// See README.md, "Deploy a whole codebase".

import { parseArgs } from "node:util";
import { codebase, toYAML } from "./codebase.js";
import { envFiles, loadApp, moduleFile } from "./load-app.js";
import { settleParams } from "./params.js";
import { sourceOf } from "./codebase-source.js";

const usage = `usage: node dist/src/codebase-main.js <module or folder> --image IMAGE [flags]
       node dist/src/codebase-main.js <folder> --git URL --revision COMMIT [flags]
       node dist/src/codebase-main.js <folder> --archive URL [flags]

  --image IMAGE        the image that has the kit and the app
  --app PATH           with --image: where the app is in it (default /app)
  --git URL            build the image on the cluster, once for all functions, from this repository
  --revision COMMIT    with --git: what to build
  --git-secret NAME    with --git: the Secret with the username and password for a private repository
  --archive URL        build it from this .tar.gz
  --path FOLDER        where the app's folder is in the repository or archive (default its root)
  --whole-source       build from the root of the source and not from --path, for an app that needs
                       files outside its folder
  --build-env N=VALUE  a setting for the buildpacks; can be given again
  --codebase NAME      its name (default "default"), as for flyerbase functions deploy
  --environment NAME   read .env.NAME after .env
  --secret NAME        the Secret with the values of defineSecret (default {codebase}-secrets)
  --bucket FROM=TO     Flyerbase's bucket for one that the code names; can be given again
  --leave-out EXPORT   no function for this export; can be given again
  --json               write one list in JSON instead of YAML`;

function stop(message: string, err?: unknown): never {
  console.error(message, ...(err === undefined ? [] : [err]));
  process.exit(1);
}

const args = (() => {
  try {
    return parseArgs({
      allowPositionals: true,
      options: {
        image: { type: "string" }, app: { type: "string" }, git: { type: "string" }, revision: { type: "string" }, "git-secret": { type: "string" },
        archive: { type: "string" }, path: { type: "string" }, "whole-source": { type: "boolean" }, "build-env": { type: "string", multiple: true },
        codebase: { type: "string", default: "default" }, environment: { type: "string" },
        secret: { type: "string" }, bucket: { type: "string", multiple: true }, "leave-out": { type: "string", multiple: true },
        json: { type: "boolean" },
      },
    });
  } catch (err) {
    return stop(`${(err as Error).message}\n${usage}`);
  }
})();
const { values, positionals } = args;
if (positionals.length !== 1 || [values.image, values.git, values.archive].filter(Boolean).length !== 1) stop(usage);
const buckets: Record<string, string> = {};
for (const b of values.bucket ?? []) {
  const [from, to, ...rest] = b.split("=");
  if (!from || !to || rest.length > 0) stop(`--bucket ${b}: want FROM=TO`);
  buckets[from] = to;
}
const from = (() => {
  const { app = "/app", git, revision, archive, path, "git-secret": gitSecret, "whole-source": whole, "build-env": buildEnv } = values;
  if (values.image) {
    if (revision || path || gitSecret || whole || buildEnv) stop(`--revision, --git-secret, --path, --whole-source and --build-env are for --git and --archive\n${usage}`);
    return { image: values.image, app };
  }
  if (values.app) stop(`--app is for --image: --path says where the app is in the source\n${usage}`);
  try {
    return sourceOf(positionals[0], { git, revision, archive, path, gitSecret, whole, buildEnv });
  } catch (err) {
    return stop((err as Error).message);
  }
})();

// Only the YAML goes to the standard output, whatever the app prints while it is loaded.
const write = process.stdout.write.bind(process.stdout);
process.stdout.write = process.stderr.write.bind(process.stderr);

let env: Record<string, string>;
let app: Record<string, unknown>;
try {
  env = envFiles(positionals[0], values.environment);
  // Parameters of the app (defineString and the like) get their values from here.
  for (const [k, v] of Object.entries(env)) process.env[k] = v;
  const shell = new Set(Object.keys(process.env));
  app = await loadApp(moduleFile(positionals[0]));
  const params = settleParams(moduleFile(positionals[0]));
  const unset = params.filter((p) => p.value === undefined).map((p) => p.name);
  if (unset.length > 0) stop(`nothing is written: the code asks for parameters that have neither a value nor a default: ${unset.join(", ")}. Set them in the codebase's .env file`);
  const others = params.filter((p) => !(p.name in env)).map((p) => `${p.name}=${p.value} (${shell.has(p.name) ? "from this shell" : "the code's default"})`);
  if (others.length > 0) console.error(`note: parameters that aren't in the .env files: ${others.join(", ")}`);
  for (const p of params) env[p.name] = p.value!;
} catch (err) {
  stop(`can't load ${positionals[0]}:`, err);
}
const out = codebase(app, {
  ...from, codebase: values.codebase, secret: values.secret, env, buckets, leaveOut: values["leave-out"],
});
for (const n of out.notes) console.error(`note: ${n}`);
if (out.refused.length > 0) {
  for (const r of out.refused) console.error(`refused: ${r}`);
  stop(`nothing is written: ${out.refused.length} of the exports can't be deployed. Leave out what you don't need, with --leave-out`);
}
if (out.functions.length === 0) stop("the code exports no functions");
write(values.json ? JSON.stringify(out.functions) : toYAML(out.functions), () => process.exit(0));
