// Sends the same REST requests to the Firestore emulator and to Flyerbase's
// Firestore endpoint, both with firestore.rules, and compares the answers: the
// HTTP status, the canonical error code, what was read, and what is stored after.
//
//   node compare.mjs <Firestore emulator host:port> <Flyerbase REST host:port>
//
// known.json lists the differences that stay, with why. A difference that isn't
// there fails, and so does one that is there and is gone.
import { readFileSync } from "node:fs";

const [reference, ours] = process.argv.slice(2);
if (!ours) throw new Error("usage: node compare.mjs <reference host:port> <flyerbase host:port>");
const read = (name) => readFileSync(new URL(name, import.meta.url), "utf8");
const db = "projects/demo/databases/(default)/documents";

const b64 = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
const now = Math.floor(Date.now() / 1000);
const token = (sub, claims) => `${b64({ alg: "none", typ: "JWT" })}.${b64({ iss: "https://securetoken.google.com/demo", aud: "demo", sub, user_id: sub,
  iat: now, exp: now + 3600, auth_time: now, firebase: { identities: {}, sign_in_provider: "custom" }, ...claims })}.`;
const callers = {
  "ann, admin of t1": token("ann", { tenant: "t1", role: "admin" }),
  "bob of t1": token("bob", { tenant: "t1", role: "member" }),
  "cat of t2": token("cat", { tenant: "t2", role: "admin" }),
  "dan without claims": token("dan", {}),
  "eve with claims of other types": token("eve", { tenant: 1, role: ["admin"] }),
  guest: null,
};

const value = (v) => typeof v === "string" ? { stringValue: v } : typeof v === "boolean" ? { booleanValue: v } : { integerValue: String(v) };
const fields = (o) => Object.fromEntries(Object.entries(o).map(([k, v]) => [k, value(v)]));
const seed = {
  "tenants/t1": { name: "one", plan: "free", open: true },
  "tenants/t2": { name: "two", plan: "free", open: false },
  "tenants/other": { name: "no number", plan: "free", open: true },
  "tenants/t1/children/c1": { owner: "ann", n: 1 },
  "tenants/t1/children/c2": { owner: "bob", n: 1 },
  "tenants/t2/children/c1": { owner: "cat", n: 1 },
  "tenants/t9/children/c1": { owner: "ann", n: 1 },
  "tenants/t1/children/c1/jobs/job-a": { state: "open" },
  "tenants/t1/children/c1/jobs/job-b": { state: "secret" },
  "notes/n1": { owner: "ann" },
  "public/p1": { a: 1 },
  "nowhere/x1": { a: 1 },
  "created/o1": { a: 1 },
  "updated/o1": { a: 1 },
  "deleted/o1": { a: 1 },
};
const missing = ["tenants/t3", "tenants/none", "tenants/t1/children/c9", "tenants/t2/children/c9", "tenants/t9/children/c9",
  "tenants/t1/children/c1/jobs/job-z", "tenants/t1/children/c1/jobs/Z", "tenants/t1/children/c9/jobs/job-a", "notes/n9", "public/p9", "nowhere/x9",
  "created/o9", "updated/o9", "deleted/o9"];
const paths = [...Object.keys(seed), ...missing];

// What a caller writes to a path, by its collection.
const data = (path, uid) => {
  const kind = path.split("/").at(-2);
  return { tenants: { name: "new", plan: "free", open: true }, children: { owner: uid, n: 2 }, jobs: { state: "done" }, notes: { owner: uid }, public: { a: 2 } }[kind] ?? { a: 2 };
};
const name = (path) => `${db}/${path}`;
const mask = { tenants: ["name"], children: ["n"], jobs: ["state"], notes: ["owner"], public: ["a"], nowhere: ["a"], created: ["a"], updated: ["a"], deleted: ["a"] };
const commit = (...writes) => ({ method: "POST", url: `${db}:commit`, body: { writes } });
const update = (path, uid) => ({ update: { name: name(path), fields: fields(data(path, uid)) }, updateMask: { fieldPaths: mask[path.split("/").at(-2)] } });
const operations = {
  get: (path) => ({ method: "GET", url: name(path) }),
  batchGet: (path) => ({ method: "POST", url: `${db}:batchGet`, body: { documents: [name(path)] } }),
  set: (path, uid) => commit({ update: { name: name(path), fields: fields(data(path, uid)) } }),
  create: (path, uid) => commit({ update: { name: name(path), fields: fields(data(path, uid)) }, currentDocument: { exists: false } }),
  update: (path, uid) => commit({ ...update(path, uid), currentDocument: { exists: true } }),
  merge: (path, uid) => commit(update(path, uid)),
  "foreign field": (path, uid) => commit({ update: { name: name(path), fields: fields({ ...data(path, uid), plan: "paid" }) } }),
  delete: (path) => commit({ delete: name(path) }),
  "delete if there": (path) => commit({ delete: name(path), currentDocument: { exists: true } }),
  "batch with one more": (path, uid) => commit({ update: { name: name("public/batch"), fields: fields({ a: 3 }) } }, { update: { name: name(path), fields: fields(data(path, uid)) } }),
  // The endpoint can't hand these to the Data API as they are.
  "write it twice": (path, uid) => commit({ update: { name: name(path), fields: fields(data(path, uid)) } }, update(path, uid)),
  "delete it and what is missing": (path) => commit({ delete: name(path) }, { delete: name("public/never") }, { update: { name: name("public/batch"), fields: fields({ a: 3 }) } }),
  "delete it twice": (path) => commit({ delete: name(path) }, { delete: name(path) }),
};
const reads = ["get", "batchGet"];

// send tries again when the server isn't ready, and counts what is no answer as
// an error of this suite, not as a difference.
async function send(host, bearer, r) {
  for (let i = 0; ; i++) {
    const res = await fetch(`http://${host}/v1/${r.url}`, { method: r.method, body: r.body && JSON.stringify(r.body),
      headers: { "Content-Type": "application/json", ...(bearer && { Authorization: `Bearer ${bearer}` }) } });
    const text = await res.text();
    if (res.status === 503 && i < 20) {
      await new Promise((f) => setTimeout(f, 100));
      continue;
    }
    let body;
    try { body = JSON.parse(text); } catch { throw new Error(`${r.method} ${r.url} on ${host}: ${res.status} ${text.slice(0, 200)}`); }
    return { status: res.status, body: Array.isArray(body) ? body[0] : body };
  }
}

const stored = async (host, path) => {
  const r = await send(host, "owner", operations.batchGet(path));
  if (r.status !== 200) throw new Error(`reading ${path} on ${host}: ${JSON.stringify(r)}`);
  return r.body.found ? JSON.stringify(sorted(r.body.found.fields)) : "nothing";
};
const sorted = (o) => o && typeof o === "object" && !Array.isArray(o) ? Object.fromEntries(Object.keys(o).sort().map((k) => [k, sorted(o[k])])) : o;

async function reset(host, path) {
  const w = (p) => seed[p] ? { update: { name: name(p), fields: fields(seed[p]) } } : { delete: name(p) };
  const r = await send(host, "owner", commit(w(path), w("public/batch")));
  if (r.status !== 200) throw new Error(`seeding ${path} on ${host}: ${JSON.stringify(r)}`);
}

async function answer(host, op, path, bearer, uid) {
  const r = await send(host, bearer, operations[op](path, uid));
  const out = [String(r.status)];
  if (r.body.error) out.push(r.body.error.status);
  else if (op === "get") out.push(JSON.stringify(sorted(r.body.fields ?? {})));
  else if (op === "batchGet") out.push(r.body.found ? JSON.stringify(sorted(r.body.found.fields)) : r.body.missing ? "missing" : "neither");
  if (!reads.includes(op)) {
    const after = await stored(host, path);
    const before = seed[path] ? JSON.stringify(sorted(fields(seed[path]))) : "nothing";
    out.push(after === before ? "unchanged" : `now ${after}`);
    if (["batch with one more", "delete it and what is missing"].includes(op) && await stored(host, "public/batch") !== "nothing") out.push("the other one saved");
    await reset(host, path);
  }
  return out.join(" ");
}

const res = await fetch(`http://${reference}/emulator/v1/projects/demo:securityRules`, { method: "PUT",
  body: JSON.stringify({ rules: { files: [{ name: "firestore.rules", content: read("firestore.rules") }] } }) });
if (!res.ok) throw new Error(`the reference refuses the rules: ${await res.text()}`);
for (const host of [reference, ours]) for (const p of paths) await reset(host, p);

const known = JSON.parse(read("known.json"));
const seenKnown = new Set();
const outcomes = {}, differences = [], errors = [];
let ran = 0;
for (const [who, bearer] of Object.entries(callers)) {
  const uid = bearer ? JSON.parse(Buffer.from(bearer.split(".")[1], "base64url")).sub : "nobody";
  for (const op of Object.keys(operations)) {
    for (const path of paths) {
      const id = `${who}: ${op} ${path}`;
      try {
        const [want, got] = await Promise.all([reference, ours].map((h) => answer(h, op, path, bearer, uid)));
        ran++;
        const kind = `${op} ${want.split(" ").slice(0, want.startsWith("200") ? 1 : 2).join(" ")}`;
        outcomes[kind] = (outcomes[kind] ?? 0) + 1;
        if (want === got) continue;
        const k = known.differences.find((d) => new RegExp(d.case).test(id) && new RegExp(d.firestore).test(want) && new RegExp(d.flyerbase).test(got));
        if (k) seenKnown.add(k);
        else differences.push(`${id}\n    Firestore: ${want}\n    Flyerbase: ${got}`);
      } catch (e) {
        errors.push(`${id}: ${e.message}`);
      }
    }
  }
}

console.log(`${ran} cases. What Firestore answers:`);
for (const [k, n] of Object.entries(outcomes).sort()) console.log(`  ${k}: ${n}`);
const gone = known.differences.filter((d) => !seenKnown.has(d));
const lost = Object.entries(known.coverage).filter(([k, n]) => (outcomes[k] ?? 0) < n);
const report = (title, list) => list.length && console.log(`\n${title}: ${list.length}\n${list.map((l) => `  ${l}`).join("\n")}`);
report("New differences", differences);
report("Known differences that are gone (take them out of known.json)", gone.map((d) => d.case));
report("Coverage lost", lost.map(([k, n]) => `${k}: ${outcomes[k] ?? 0} cases, were ${n}`));
report("Errors of this suite, no answer to compare", errors);
console.log(`\nKnown differences: ${seenKnown.size}`);
process.exit(differences.length || gone.length || lost.length || errors.length ? 1 : 0);
