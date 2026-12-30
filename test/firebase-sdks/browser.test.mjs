// Bundles browser-app.mjs, serves it, and runs it in Chromium twice: with
// streaming WebChannel and with forced long polling.
import { test } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { build } from "esbuild";
import { chromium } from "playwright";
import { signIn } from "./client-app.mjs";
import { killedSince } from "./repeats.mjs";

test("full web SDK in Chromium", async (t) => {
  // The user signs in here: the page's origin isn't one that the Auth API lets in.
  const { FLYERBASE_HOST } = process.env;
  const env = { FLYERBASE_HOST, USER_TOKEN: FLYERBASE_HOST && await signIn() };
  const define = Object.fromEntries(Object.entries(env).map(([k, v]) => [`process.env.${k}`, v ? JSON.stringify(v) : "undefined"]));
  const out = await build({ entryPoints: [new URL("./browser-app.mjs", import.meta.url).pathname], bundle: true, write: false, format: "esm", define });
  const js = out.outputFiles[0].text;
  const srv = http.createServer((req, res) => {
    if (req.url.startsWith("/app.js")) return res.writeHead(200, { "Content-Type": "text/javascript" }).end(js);
    res.writeHead(200, { "Content-Type": "text/html" }).end(`<!doctype html><meta charset="utf-8"><script type="module" src="/app.js"></script>`);
  });
  await new Promise((r) => srv.listen(0, "127.0.0.1", r));
  const browser = await chromium.launch();
  try {
    for (const mode of ["", "longpoll"]) {
      await t.test(mode || "streaming", async () => {
        const start = Date.now();
        const page = await browser.newPage({ ignoreHTTPSErrors: !!FLYERBASE_HOST });
        page.on("console", (m) => m.type() === "error" && console.error("[browser]", m.text()));
        await page.goto(`http://127.0.0.1:${srv.address().port}/?${mode}`);
        const results = await page.waitForFunction(() => window.__results, null, { timeout: 60000 }).then((h) => h.jsonValue());
        for (const r of results) console.log(`${r.ok ? "PASS" : "FAIL"} ${r.name}${r.ok ? "" : ": " + r.detail}`);
        assert.ok(results.length >= 8, `${results.length} checks ran`);
        assert.ok(results.every((r) => r.ok));
        const repeats = results.filter((r) => r.repeat).map((r) => r.name);
        assert.ok(repeats.length === 0 || killedSince(start), `sent again though already saved: ${repeats}`);
        await page.close();
      });
    }
  } finally {
    await browser.close();
    srv.close();
  }
});
