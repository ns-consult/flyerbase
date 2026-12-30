// Writes a Function resource for each function of a Firebase codebase:
//
//   node dist/src/codebase-main.js ./functions --image ghcr.io/acme/functions@sha256:... > functions.yaml
//
// See README.md, "Deploy a whole codebase".

import { parseArgs } from "node:util";
import { codebase, toYAML } from "./codebase.js";
import { envFiles, loadApp, moduleFile } from "./load-app.js";

const usage = `usage: node dist/src/codebase-main.js <module or folder> --image IMAGE [flags]

  --image IMAGE        the image that has the kit and the app
  --app PATH           where the app is in the image (default /app)
  --codebase NAME      its name (default "default"), as for flyerbase functions deploy
  --environment NAME   read .env.NAME after .env
  --secret NAME        the Secret with the values of defineSecret (default {codebase}-secrets)
  --bucket FROM=TO     Flyerbase's bucket for one that the code names; can be given again
  --leave-out EXPORT   no function for this export; can be given again`;

function stop(message: string, err?: unknown): never {
  console.error(message, ...(err === undefined ? [] : [err]));
  process.exit(1);
}

const args = (() => {
  try {
    return parseArgs({
      allowPositionals: true,
      options: {
        image: { type: "string" }, app: { type: "string", default: "/app" }, codebase: { type: "string", default: "default" }, environment: { type: "string" },
        secret: { type: "string" }, bucket: { type: "string", multiple: true }, "leave-out": { type: "string", multiple: true },
      },
    });
  } catch (err) {
    return stop(`${(err as Error).message}\n${usage}`);
  }
})();
const { values, positionals } = args;
if (positionals.length !== 1 || !values.image) stop(usage);
const buckets: Record<string, string> = {};
for (const b of values.bucket ?? []) {
  const [from, to, ...rest] = b.split("=");
  if (!from || !to || rest.length > 0) stop(`--bucket ${b}: want FROM=TO`);
  buckets[from] = to;
}

// Only the YAML goes to the standard output, whatever the app prints while it is loaded.
const write = process.stdout.write.bind(process.stdout);
process.stdout.write = process.stderr.write.bind(process.stderr);

let env: Record<string, string>;
let app: Record<string, unknown>;
try {
  env = envFiles(positionals[0], values.environment);
  // Parameters of the app (defineString and the like) get their values from here.
  for (const [k, v] of Object.entries(env)) process.env[k] = v;
  app = await loadApp(moduleFile(positionals[0]));
} catch (err) {
  stop(`can't load ${positionals[0]}:`, err);
}
const out = codebase(app, {
  image: values.image, app: values.app, codebase: values.codebase, secret: values.secret, env, buckets, leaveOut: values["leave-out"],
});
for (const n of out.notes) console.error(`note: ${n}`);
if (out.refused.length > 0) {
  for (const r of out.refused) console.error(`refused: ${r}`);
  stop(`nothing is written: ${out.refused.length} of the exports can't be deployed. Leave out what you don't need, with --leave-out`);
}
if (out.functions.length === 0) stop("the code exports no functions");
write(toYAML(out.functions), () => process.exit(0));
