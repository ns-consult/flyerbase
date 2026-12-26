// Makes allowed.json with the code of the page at /allow/, for TestAllowPageAgrees:
//   node internal/deskcli/testdata/allowed.mjs > /tmp/allowed.json
//   mv /tmp/allowed.json internal/deskcli/testdata/allowed.json
import { readFileSync } from "node:fs";
import { webcrypto } from "node:crypto";

const code = readFileSync(new URL("../../deskui/ui/allow/allow.js", import.meta.url), "utf8");
const nowhere = { addEventListener() {} }, session = new Map();
const location = { hash: "" }, page = {};
const sessionStorage = { getItem: (k) => session.get(k) ?? null, setItem: (k, v) => session.set(k, v) };
const { asked, codeOf, seal, to64 } = new Function("document", "window", "page", "location", "sessionStorage",
  code + "\nreturn { asked, codeOf, seal, to64 };")(nowhere, nowhere, page, location, sessionStorage);

const P256 = { name: "ECDH", namedCurve: "P-256" }, base = "https://desk.example.com/desk";
const keys = [], parts = [];
for (const [client, model] of [["claude-code-3", "claude-opus-5-6"], ["antigravity", "google/gemini+4:neon@x"]]) {
  const pair = await webcrypto.subtle.generateKey(P256, true, ["deriveBits"]);
  const pub = to64(new Uint8Array(await webcrypto.subtle.exportKey("raw", pair.publicKey)));
  keys.push((await webcrypto.subtle.exportKey("jwk", pair.privateKey)).d);
  parts.push(`client=${encodeURIComponent(client)}&model=${encodeURIComponent(model)}&key=${pub}&at=1798329600`);
}
location.hash = "#" + parts.join("&");
const agents = await asked(), out = { Base: base, Link: base + "/allow/" + location.hash, Code: await codeOf(agents), Agents: [] };
for (const [i, a] of agents.entries()) {
  const Text = `a refresh token for ${a.client}, naïvely ✓`;
  out.Agents.push({ Private: Buffer.from(keys[i], "base64url").toString("base64"), ID: a.id, Sealed: await seal(a, Text), Text });
}
console.log(JSON.stringify(out, null, 2));
