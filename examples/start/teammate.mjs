// How a coding tool takes part in the app: as an agent that acts for "you",
// under rules/. See GUIDE.md.
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const state = join(dirname(fileURLToPath(import.meta.url)), ".flyerbase");
if (!existsSync(join(state, "url"))) {
  console.error("The app isn't running. Start it first: node start.mjs");
  process.exit(1);
}
const url = readFileSync(join(state, "url"), "utf8");
// The emulator trusts these claims. On a real environment the Auth API signs them.
const token = Buffer.from(JSON.stringify({ sub: "assistant", kind: "agent", obo: "you", agent_revision: "1" })).toString("base64url");
const stop = (why) => {
  console.error(why);
  process.exit(1);
};
const call = async (method, path, body) => {
  const res = await fetch(url + path, {
    method,
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: body && JSON.stringify(body),
  });
  if (res.status === 403) {
    console.log("REFUSED by the rules (403). The assistant may not do this.");
    process.exit(3);
  }
  if (!res.ok) stop(`${res.status} ${await res.text()}`);
  return res.status === 204 ? undefined : res.json().catch(() => undefined);
};
// "strong" waits for what was just written, so that a list after a change has it.
const list = async () => (await call("POST", "/v1/query", { collection: "items", limit: 200, consistency: "strong" })).documents;

// What the assistant has seen, so `wait` only wakes for what people did since.
const seenFile = join(state, "seen.json");
const show = (d) => ({ id: d.path.split("/").pop(), ...d.data });

const [cmd, ...args] = process.argv.slice(2);
// name=value is text, so that a book can be called 1984. name:=value is a number, true or false.
const fields = (pairs) => Object.fromEntries(pairs.map((p) => {
  const [, name, how, value] = p.match(/^(\w+)(:?=)(.*)$/s) ?? stop(`write fields as name=value or name:=number, not ${p}`);
  if (how === "=") return [name, value];
  if (!/^(-?\d+|true|false)$/.test(value)) stop(`${name}:= takes a whole number, true or false, not ${value}`);
  return [name, JSON.parse(value)];
}));

if (cmd === "list") {
  for (const d of await list()) console.log(JSON.stringify(show(d)));
} else if (cmd === "add") {
  const id = `a${Date.now()}`;
  await call("POST", `/v1/documents/items/${id}`, { status: "todo", ...fields(args), by: "assistant", at: Date.now() });
  console.log(`added ${id}`);
} else if (cmd === "change" && args.length > 1) {
  const set = { ...fields(args.slice(1)), by: "assistant" };
  const mask = Object.keys(set).join(",");
  await call("PATCH", `/v1/documents/items/${args[0]}?updateMask=${mask}`, set);
  console.log(`changed ${args[0]}`);
} else if (cmd === "delete" && args.length === 1) {
  await call("DELETE", `/v1/documents/items/${args[0]}`);
  console.log(`deleted ${args[0]}`);
} else if (cmd === "wait") {
  const until = Date.now() + Number(args[0] ?? 90) * 1000;
  let seen = existsSync(seenFile) ? JSON.parse(readFileSync(seenFile, "utf8")) : {};
  for (;;) {
    const now = Object.fromEntries((await list()).map((d) => [d.path, show(d)]));
    const news = [
      ...Object.keys(now).filter((p) => now[p].by !== "assistant" && JSON.stringify(now[p]) !== JSON.stringify(seen[p])).map((p) => `changed ${JSON.stringify(now[p])}`),
      ...Object.keys(seen).filter((p) => !now[p]).map((p) => `deleted ${JSON.stringify(seen[p])}`),
    ];
    writeFileSync(seenFile, JSON.stringify(now));
    seen = now;
    if (news.length) {
      console.log(news.join("\n"));
      break;
    }
    if (Date.now() > until) {
      console.log("nothing yet");
      break;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
} else {
  console.log(`node teammate.mjs list
node teammate.mjs add title="Buy oat milk" note="..." pages:=304
node teammate.mjs change <id> status=doing
node teammate.mjs delete <id>
node teammate.mjs wait [seconds]     prints what people changed since the last wait`);
  process.exit(cmd ? 2 : 0);
}
