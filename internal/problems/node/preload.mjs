// Loaded into the process of each test file before anything else (node.go). It says on
// standard output which test runs and how each went, signed with a key that only this run
// knows, and that the file got to its end: a process that a change ends early looks to
// node:test as if all had passed. In a run that makes tests fail, each does as its
// last step.
//
// The change's code runs in the same process and could replace whatever a program can
// replace. So what signs is worked out here with numbers alone, by functions that were taken
// aside before that code loaded.
import assert from "node:assert";
import { AsyncResource } from "node:async_hooks";
import { readFileSync, rmSync } from "node:fs";
import { createRequire, syncBuiltinESMExports } from "node:module";
import { after, afterEach, before, beforeEach } from "node:test";

// The key is there for one process, the test file's own. The one that starts it also loads
// this, and so may others that a test starts.
function take() {
  if (!process.env.NODE_TEST_CONTEXT) return {};
  const secret = new URL("run.json", import.meta.url);
  try {
    return JSON.parse(readFileSync(secret, "utf8"));
  } catch {
    return {};
  } finally {
    rmSync(secret, { force: true });
  }
}
const { key, word, fail, fails } = take();
const write = process.stdout.write.bind(process.stdout);
const file = process.argv[1];
const { apply } = Reflect;
const { charCodeAt } = String.prototype;
const { freeze, getPrototypeOf } = Object;
const { sqrt, cbrt, floor } = Math;
const digits = "0123456789abcdef";

// SHA-256 of an array of bytes.
const K = [], H = [];
for (let n = 2; K.length < 64; n++) {
  let prime = true;
  for (let d = 2; d * d <= n; d++) if (n % d === 0) prime = false;
  if (!prime) continue;
  if (H.length < 8) H.push(((sqrt(n) - floor(sqrt(n))) * 2 ** 32) | 0);
  K.push(((cbrt(n) - floor(cbrt(n))) * 2 ** 32) | 0);
}
function sha256(bytes, length) {
  let a, b, c, d, e, f, g, h;
  let h0 = H[0], h1 = H[1], h2 = H[2], h3 = H[3], h4 = H[4], h5 = H[5], h6 = H[6], h7 = H[7];
  const end = (floor((length + 8) / 64) + 1) * 64;
  const at = (i) => (i < length ? bytes[i] : i === length ? 128 : i >= end - 4 ? ((length * 8) >>> (8 * (end - 1 - i))) & 255 : 0);
  const w = { __proto__: null };
  const turn = (x, n) => (x >>> n) | (x << (32 - n));
  for (let from = 0; from < end; from += 64) {
    for (let i = 0; i < 64; i++) {
      if (i < 16) {
        const j = from + 4 * i;
        w[i] = (at(j) << 24) | (at(j + 1) << 16) | (at(j + 2) << 8) | at(j + 3);
      } else {
        const x = w[i - 15], y = w[i - 2];
        w[i] = (w[i - 16] + (turn(x, 7) ^ turn(x, 18) ^ (x >>> 3)) + w[i - 7] + (turn(y, 17) ^ turn(y, 19) ^ (y >>> 10))) | 0;
      }
    }
    a = h0; b = h1; c = h2; d = h3; e = h4; f = h5; g = h6; h = h7;
    for (let i = 0; i < 64; i++) {
      const t = (h + (turn(e, 6) ^ turn(e, 11) ^ turn(e, 25)) + ((e & f) ^ (~e & g)) + K[i] + w[i]) | 0;
      const u = ((turn(a, 2) ^ turn(a, 13) ^ turn(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) | 0;
      h = g; g = f; f = e; e = (d + t) | 0; d = c; c = b; b = a; a = (t + u) | 0;
    }
    h0 = (h0 + a) | 0; h1 = (h1 + b) | 0; h2 = (h2 + c) | 0; h3 = (h3 + d) | 0;
    h4 = (h4 + e) | 0; h5 = (h5 + f) | 0; h6 = (h6 + g) | 0; h7 = (h7 + h) | 0;
  }
  const words = { __proto__: null, 0: h0, 1: h1, 2: h2, 3: h3, 4: h4, 5: h5, 6: h6, 7: h7 };
  const out = { __proto__: null };
  for (let i = 0; i < 32; i++) out[i] = (words[i >> 2] >>> (24 - 8 * (i & 3))) & 255;
  return out;
}

// HMAC of an ASCII string, in hex. The key has less than 64 characters.
function sign(text) {
  const inner = { __proto__: null }, outer = { __proto__: null };
  for (let i = 0; i < 64; i++) {
    const k = i < key.length ? apply(charCodeAt, key, [i]) : 0;
    inner[i] = k ^ 0x36;
    outer[i] = k ^ 0x5c;
  }
  for (let i = 0; i < text.length; i++) inner[64 + i] = apply(charCodeAt, text, [i]);
  const sum = sha256(inner, 64 + text.length);
  for (let i = 0; i < 32; i++) outer[64 + i] = sum[i];
  const mac = sha256(outer, 96);
  let hex = "";
  for (let i = 0; i < 32; i++) hex += digits[mac[i] >> 4] + digits[mac[i] & 15];
  return hex;
}

// A string as JSON has it, in ASCII.
function quote(s) {
  let out = '"';
  for (let i = 0; i < s.length; i++) {
    const c = apply(charCodeAt, s, [i]);
    out += c >= 32 && c < 127 && c !== 34 && c !== 92 ? s[i] : "\\u" + digits[c >> 12] + digits[(c >> 8) & 15] + digits[(c >> 4) & 15] + digits[c & 15];
  }
  return out + '"';
}

// Each is numbered, so that none can go missing or be there twice.
let said = 0;
function say(what, name) {
  const text = `[${said++},"${what}",${quote(name)}]`;
  write(`\n${word} ${sign(text)} ${text}\n`);
}

// What a test says of itself is read by getters that all of them share.
const keep = (t) => {
  for (let x = getPrototypeOf(t); x && x !== Object.prototype; x = getPrototypeOf(x)) freeze(x);
};
if (key) {
  before(keep);
  beforeEach((t) => {
    keep(t);
    say("start", t.fullName);
  });
  afterEach((t) => {
    say(t.passed && !t.error ? "pass" : "fail", t.fullName);
    if (fail) throw fails; // a string, since an Error runs what a program can replace
  });
  after(() => say("done", file));

  // What node:test notes of a test would never get there if these had a property of that name.
  // Its own object for a test is an AsyncResource, too.
  Object.preventExtensions(Object.prototype);
  freeze(AsyncResource);
  freeze(AsyncResource.prototype);

  // Nor may a program find that object, or the key, by what looks into the running one.
  const require = createRequire(import.meta.url);
  const shut = (of, names) => {
    for (const name of names) {
      const value = function () {
        throw new Error(`${name} isn't there in a check`);
      };
      Object.defineProperty(of, name, { value, writable: false, configurable: false, enumerable: true });
    }
  };
  shut(require("node:async_hooks"), ["executionAsyncResource", "createHook"]);
  shut(require("node:v8"), ["getHeapSnapshot", "writeHeapSnapshot", "setHeapSnapshotNearHeapLimit", "setFlagsFromString", "queryObjects"]);
  // The second is made of the first as it loads.
  for (const x of [require("node:inspector"), require("node:inspector/promises")]) shut(x, ["Session", "open"]);
  shut(process, ["binding", "_linkedBinding", "_debugProcess"]);

  // Every module in the process shares the assertions, so code under test could replace
  // them. Node's own insides don't change with what a program does to its globals.
  const seen = new Set();
  function freezeAll(x) {
    if (x === null || (typeof x !== "object" && typeof x !== "function") || seen.has(x)) return;
    seen.add(x);
    freeze(x);
    for (const d of Object.values(Object.getOwnPropertyDescriptors(x))) if ("value" in d) freezeAll(d.value);
  }
  freezeAll(assert);
  freezeAll(require("node:assert/strict"));
  const tests = require("node:test");
  for (const x of [tests, tests.test, tests.it, tests.describe, tests.suite]) freeze(x);
  syncBuiltinESMExports();
}
