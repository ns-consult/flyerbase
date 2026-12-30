// Firebase's own command line code against its Auth emulator, for
// TestWayBackToFirebase (internal/auth/firebaseback_test.go):
//
//   node users.cjs export PROJECT        writes `firebase auth:export` to stdout
//   node users.cjs import PROJECT < FILE checks and loads a file like auth:import
//
// FIREBASE_TOOLS is the directory of an installed firebase-tools, and
// FIREBASE_AUTH_EMULATOR_HOST the emulator. The modules are used rather than the
// commands, since those first ask Google whether the caller may.
const { readFileSync } = require("node:fs");
const { join } = require("node:path");

const base = `http://${process.env.FIREBASE_AUTH_EMULATOR_HOST}/www.googleapis.com`;
process.env.FIREBASE_GOOGLE_URL = process.env.FIREBASE_TOKEN_URL = base;
const lib = (name) => require(join(process.env.FIREBASE_TOOLS, "lib", name));
const [what, project] = process.argv.slice(2);

async function exportUsers() {
  lib("apiv2").setAccessToken("owner");
  let out = "";
  await lib("accountExporter").serialExportUsers(project, { format: "json", batchSize: 1000, writeStream: { write: (s) => void (out += s) } });
  process.stdout.write(`{"users": [${out}]}`);
}

async function importUsers() {
  const { users } = JSON.parse(readFileSync(0, "utf8"));
  const { validateUserJson } = lib("accountImporter");
  for (const u of users) {
    const { error } = validateUserJson(u);
    if (error) throw new Error(error);
  }
  // What the command sends (genUploadAccountPostBody). Firebase then replaces the
  // users who are there. The emulator does so only when asked.
  const renamed = users.map(({ lastSignedInAt, ...u }) => ({ ...u, lastLoginAt: lastSignedInAt }));
  const res = await fetch(`http://${process.env.FIREBASE_AUTH_EMULATOR_HOST}/identitytoolkit.googleapis.com/v1/projects/${project}/accounts:batchCreate`, {
    method: "POST",
    headers: { authorization: "Bearer owner", "content-type": "application/json" },
    body: JSON.stringify({ users: renamed, allowOverwrite: true, sanityCheck: true }),
  });
  const body = await res.json();
  if (!res.ok || body.error?.length) throw new Error(JSON.stringify(body));
}

(what === "export" ? exportUsers() : importUsers()).catch((err) => {
  console.error(err);
  process.exit(1);
});
