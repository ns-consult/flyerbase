// CI's check of this folder: it starts, the assistant can add, change and ask,
// it is refused when it deletes, and a person can delete.
import { spawn, spawnSync } from "node:child_process";
import { readFileSync, rmSync } from "node:fs";
import assert from "node:assert/strict";

process.chdir(import.meta.dirname);
rmSync(".flyerbase/data", { recursive: true, force: true });
const app = spawn("node", ["start.mjs"], { stdio: ["ignore", "pipe", "inherit"] });
try {
  const page = await new Promise((ok, no) => {
    let out = "";
    app.stdout.on("data", (b) => {
      out += b;
      const m = out.match(/(http:\S+)\/\?me=friend/);
      if (m) ok(m[1]);
    });
    app.on("exit", () => no(new Error("start.mjs stopped")));
    setTimeout(() => no(new Error("not ready after 5 minutes")), 300_000).unref();
  });
  for (const [path, type] of [["/", "text/html"], ["/app.js", "text/javascript"], ["/sdk/index.js", "text/javascript"]]) {
    const res = await fetch(page + path);
    assert.equal(res.status, 200, path);
    assert.equal(res.headers.get("content-type"), type, path);
  }
  assert.equal((await fetch(page + "/%2e%2e%2fstart.mjs")).status, 404);

  const me = (...args) => {
    const r = spawnSync("node", ["teammate.mjs", ...args], { encoding: "utf8" });
    return { code: r.status, out: r.stdout + r.stderr };
  };
  const id = me("add", "title=Book the room").out.trim().split(" ")[1];
  assert.equal(me("change", id, "status=doing", "ask=Can I delete this?").code, 0);
  const refused = me("delete", id);
  assert.equal(refused.code, 3, refused.out);
  assert.match(refused.out, /REFUSED/);
  assert.match(me("list").out, /"ask":"Can I delete this\?"/);
  assert.match(me("wait", "0").out, /nothing yet/);

  const person = Buffer.from('{"sub":"you"}').toString("base64url");
  const url = readFileSync(".flyerbase/url", "utf8");
  const res = await fetch(`${url}/v1/documents/items/${id}`, { method: "DELETE", headers: { Authorization: `Bearer ${person}` } });
  assert.ok(res.ok, `a person's delete: ${res.status}`);
  assert.match(me("wait", "10").out, /^deleted .*Book the room/);
  console.log("ok");
} finally {
  app.removeAllListeners("exit");
  app.kill("SIGINT");
}
