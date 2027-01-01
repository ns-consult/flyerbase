// Shared by the desk's pages: the element helper, calls to the desk's MCP
// tools as plain JSON-RPC POSTs with the person's token, and sign-in (a
// pasted token, Google through the Auth API's token exchange, or the site
// that serves the pages). Every
// value from the desk is set with textContent.
"use strict";

const TOKEN = "flyerbase.locks.token", REFRESH = "flyerbase.locks.refresh";
let config = {}, tools = new Set(), error = "";
// page.start runs the page again, after a sign-in or a sign-out.
const page = { start: async () => {} };

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "text") e.textContent = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? "" : v);
  }
  for (const k of kids.flat()) if (k != null && k !== false && k !== "") e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  return e;
}

// rpc calls one desk tool. A refusal comes back as an Error with the
// desk's own words.
let rpcId = 0;
async function rpc(method, params) {
  const headers = { "Content-Type": "application/json", Accept: "application/json, text/event-stream" };
  const tok = sessionStorage.getItem(TOKEN);
  if (tok) headers.Authorization = "Bearer " + tok;
  const res = await fetch(new URL("../mcp", location.href), { method: "POST", headers, body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcId, method, params }) });
  if (res.status === 401 && tok && await refresh()) return rpc(method, params);
  if (res.status === 401) { sessionStorage.removeItem(TOKEN); throw new Error("Your sign-in ran out. Sign in again."); }
  const body = await res.json().catch(() => null);
  if (!res.ok || !body) throw new Error(`The desk answered ${res.status}.`);
  if (body.error) throw new Error(body.error.message || "The desk refused.");
  return body.result;
}

async function call(name, args) {
  const r = await rpc("tools/call", { name, arguments: args });
  const text = (r.content || []).map((c) => c.text || "").join(" ");
  if (r.isError) throw new Error(text || "The desk refused.");
  return r.structuredContent || JSON.parse(text);
}

// siteToken asks the site's own sign-in (config.siteAuth) for a fresh token.
// The site keeps the longer-lived one where no script reads it.
async function siteToken() {
  const r = await fetch(config.siteAuth + "/token", { method: "POST", headers: { "X-Flyerbase-Console": "1" } }).catch(() => null);
  if (!r || r.status !== 200) return false;
  sessionStorage.setItem(TOKEN, (await r.json()).access_token);
  return true;
}

async function refresh() {
  if (config.siteAuth && await siteToken()) return true;
  const rt = sessionStorage.getItem(REFRESH);
  if (!rt || !config.authUrl) return false;
  const r = await fetch(config.authUrl + "/v1/token", { method: "POST", body: new URLSearchParams({ grant_type: "refresh_token", refresh_token: rt }) });
  if (!r.ok) { sessionStorage.removeItem(REFRESH); return false; }
  sessionStorage.setItem(TOKEN, (await r.json()).access_token);
  return true;
}

// Google signs the person in; the Auth API swaps Google's ID token for a
// Flyerbase one. The page keeps it for this tab only.
async function exchange(googleToken) {
  const r = await fetch(config.authUrl + "/v1/token", { method: "POST", body: new URLSearchParams({
    grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
    subject_token: googleToken, subject_token_type: "urn:ietf:params:oauth:token-type:id_token" }) });
  const b = await r.json().catch(() => ({}));
  if (!r.ok) { error = "Sign-in failed: " + (b.error_description || r.status); page.start(); return; }
  sessionStorage.setItem(TOKEN, b.access_token);
  if (b.refresh_token) sessionStorage.setItem(REFRESH, b.refresh_token);
  await page.start();
}

async function signOut() {
  if (config.siteAuth) await fetch(config.siteAuth + "/logout", { method: "POST", headers: { "X-Flyerbase-Console": "1" } }).catch(() => {});
  sessionStorage.removeItem(TOKEN); sessionStorage.removeItem(REFRESH);
  if (window.google && google.accounts) google.accounts.id.disableAutoSelect();
  page.start();
}

function renderWho() {
  if (config.project) { projectWho(); return; }
  const box = document.getElementById("who"), idea = document.getElementById("toideas"), at = new URLSearchParams(location.search).get("problem");
  if (idea) idea.href = "../ideas/" + (at ? "?problem=" + encodeURIComponent(at) : "");
  if (sessionStorage.getItem(TOKEN)) {
    box.replaceChildren(el("span", { text: page.signedIn ? page.signedIn() : "Signed in." }),
      el("a", { href: "../devices/", text: "Your devices" }),
      el("button", { class: "btn", type: "button", text: "Sign out", onclick: signOut }));
    return;
  }
  if (config.siteAuth) {
    const back = encodeURIComponent(location.pathname + location.search);
    box.replaceChildren(el("span", { text: "Viewing as a guest." }), el("a", { class: "btn", href: config.siteAuth + "/login?return=" + back, text: "Sign in" }));
    return;
  }
  // Not under someone's pasting: a live page draws itself again at any time.
  if (box.querySelector("input:focus")) return;
  const paste = el("input", { type: "password", placeholder: "or paste your Flyerbase token", "aria-label": "Flyerbase token", autocomplete: "off" });
  paste.addEventListener("change", () => { if (paste.value.trim()) { sessionStorage.setItem(TOKEN, paste.value.trim()); page.start(); } });
  const g = el("div", { id: "gsi" });
  box.replaceChildren(el("span", { text: "Viewing as a guest." }), g, paste);
  if (config.googleClientId) loadGoogle(g);
}

let gsiLoading = null;
function loadGoogle(slot) {
  gsiLoading = gsiLoading || new Promise((ok, fail) => {
    const s = el("script", { src: "https://accounts.google.com/gsi/client", async: true });
    s.addEventListener("load", ok); s.addEventListener("error", fail);
    document.head.append(s);
  });
  gsiLoading.then(() => {
    google.accounts.id.initialize({ client_id: config.googleClientId, callback: (r) => exchange(r.credential) });
    google.accounts.id.renderButton(slot, { theme: "filled_black", size: "medium", text: "signin_with" });
  }).catch(() => slot.replaceChildren(el("span", { class: "muted", text: "Google sign-in didn't load." })));
}

// askApp calls an environment of the project on show, at a place from config.project.data or functions.
// Whoever serves that says who may (internal/boards, data.go).
async function askApp(at, method, path, body, headers) {
  const r = await fetch(`${at}/${path}`, { method, headers: { ...(body ? { "Content-Type": "application/json" } : {}), ...headers }, body: body && JSON.stringify(body) })
    .catch(() => { throw new Error("There is no answer. Look whether you are online, and try again."); });
  const json = /json/.test(r.headers.get("Content-Type") || "");
  const b = json ? await r.json().catch(() => ({})) : {};
  if (r.ok && json) return b;
  // Whoever serves this page shows a page of its own to somebody who isn't in any more.
  const e = new Error(r.ok ? "You are signed out. Load this page again to sign in." : b.error_description || (typeof b.error === "string" ? b.error : b.error?.message) || `The app answered ${r.status}.`);
  e.status = r.status;
  throw e;
}

function ago(t) {
  const s = Math.round((Date.now() - new Date(t)) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return Math.round(s / 60) + "m ago";
  if (s < 86400) return Math.round(s / 3600) + "h ago";
  return Math.round(s / 86400) + "d ago";
}

// tok writes a token count the short way: 940, 12k, 3.4M.
function tok(n) {
  if (!n) return "0";
  if (n < 1000) return String(n);
  if (n < 1e6) return (n < 1e4 ? (n / 1e3).toFixed(1) : Math.round(n / 1e3)) + "k";
  return (n < 1e7 ? (n / 1e6).toFixed(1) : Math.round(n / 1e6)) + "M";
}

// problemList reads the problems this caller can see, and picks the one in
// ?problem=, else the first.
async function problemList() {
  const list = await rpc("tools/list", {});
  tools = new Set((list.tools || []).map((t) => t.name));
  const rel = document.getElementById("torelease");
  if (rel) rel.hidden = !tools.has("desk_changes");
  const idea = document.getElementById("toideas");
  if (idea) idea.hidden = !tools.has("desk_ideas");
  const ps = (await call("desk_problems", {})).problems || [];
  const want = new URLSearchParams(location.search).get("problem");
  const pick = (ps.find((p) => p.id === want) || ps[0] || {}).id || want || "", mine = document.getElementById("tomine");
  if (mine && pick) mine.href = "../mine/?problem=" + encodeURIComponent(pick);
  return { problems: ps, problem: pick };
}

// rounds counts attacked versions of a task's tests.
const rounds = (n) => n > 1 ? `${n} attacked versions` : "one attacked version";

// noProblem says why a page has nothing to show yet. A guest sees only
// public problems, so signing in can bring up more.
function noProblem(what) {
  const guest = !sessionStorage.getItem(TOKEN);
  return el("div", { class: "banner info", role: "status" }, el("b", { text: guest ? "No public problem is open yet." : "No problem is open to you yet." }),
    ` ${what} as soon as one is; this page keeps looking.` + (guest ? " If you belong to a private one, sign in to see it." : ""));
}

async function loadConfig() {
  try { config = await (await fetch("../shared/config.json")).json(); } catch { config = {}; }
  if (config.project) projectFrame(config.project);
  else if (config.siteAuth) linkHome();
  if (config.siteAuth && !sessionStorage.getItem(TOKEN)) await siteToken();
}

// linkHome makes the name in the header lead to the console, where the desk runs behind
// one: it serves these pages under /desk/.
function linkHome() {
  const brand = document.querySelector("header .brand");
  if (!brand || brand.localName === "a") return;
  brand.replaceWith(el("a", { class: "brand", href: "../../", title: "To the console" }, [el("span", { class: "muted", "aria-hidden": "true", text: "‹" }), ...brand.childNodes]));
}

// projectFrame puts the pages in a project that has other pages too, such as one of a
// hosted service: its name in the header, its pages beside these, and of these only those
// that say something there. project is {name, home, app, agents, hide, tabs: [{name, href, on}],
// people: {uid: name}, releases, data, dataWhy, files, list, functions}: release/project.js, data/data.js,
// files/files.js, people/people.js and functions/functions.js have the last ones.
function projectFrame(p) {
  if (document.querySelector(".frame")) return;
  document.title = `${document.title === "Shared problem" ? "Roadmap" : document.title} · ${p.name}`;
  const brand = document.querySelector("header .brand"), tabs = document.querySelector("header .tabs"), main = document.getElementById("main");
  brand.replaceWith(el("a", { class: "brand", href: p.home, title: "To all your apps" }, el("span", { class: "logo", "aria-hidden": "true" }), "Flyerbase ", el("span", { class: "muted", text: p.name })));
  for (const a of tabs.querySelectorAll("a")) if ((p.hide || []).some((name) => a.getAttribute("href") === `../${name}/`)) a.remove();
  // A page beside these, such as the data, has none of them.
  const alone = !tabs.children.length;
  if (p.agents && !alone) tabs.append(el("a", { href: p.agents, text: "Add agents" }));
  const side = el("nav", { class: "sidenav", "aria-label": p.name }, (p.tabs || []).map((t) => el("a", { href: t.href, "aria-current": (alone ? [t.href, t.at].includes(location.pathname) : t.on) ? "page" : null, text: t.name })));
  const framed = el("div", { class: "framed" });
  main.replaceWith(el("div", { class: "frame" }, side, framed));
  framed.append(...(alone ? [] : [tabs]), main);
  if (alone) tabs.remove();
}

function projectWho() {
  const box = document.getElementById("who"), p = config.project;
  box.replaceChildren(...[sessionStorage.getItem(TOKEN) ? null : el("a", { class: "btn", href: p.home, text: "Sign in" }), p.app ? el("a", { class: "btn", href: p.app, target: "_blank", rel: "noopener", text: "Open the app" }) : null].filter(Boolean));
}

// tab is the link to another of these pages, or a stand-in where a project hides it.
const tab = (id) => document.getElementById(id) || el("a");
// joinHref is where a person starts an agent of theirs.
const joinHref = () => (config.project && config.project.agents) || "../join/";
// doneWord is what finished work is called on a board that has no branch for it: in a
// project, it is online by then. With a branch, that and Released come after it.
const doneWord = (s) => !s.untested ? "Merged" : config.project && !s.branch ? "Online" : "Done";

// claims reads a JWT's payload, or {}. It only decides what the page offers
// and who it calls "you";
// the desk checks the token itself.
function claims(tok) {
  try { return JSON.parse(atob(tok.split(".")[1].replace(/-/g, "+").replace(/_/g, "/"))) || {}; } catch { return {}; }
}

// The desk names a person by their uid, which no reader knows, and their own
// agent client:{client}:{uid}. These put both in words.
const UID = "[0-9A-HJKMNP-TV-Z]{26}";
function viewer() { return String(claims(sessionStorage.getItem(TOKEN) || "").sub || "").split(":").pop(); }
const tail = (uid) => `(…${uid.slice(-4)})`;

function personName(uid) {
  if (!uid) return "someone";
  if (uid === viewer()) return "you";
  const people = config.project?.people;
  if (people && Object.hasOwn(people, uid)) return people[uid];
  return new RegExp(`^${UID}$`).test(uid) ? "someone " + tail(uid) : uid;
}

// People's own agents go by birds, one list for each maker, as client names such as
// claude-code-2 say little and look alike. A name comes from the id alone, so it is the same
// on every page and stays. Renaming or reordering birds renames agents: add at the end only
// with care, as the length counts too.
const FLOCKS = [
  { is: /^claude/, maker: "Claude", birds: ["Heron", "Wren", "Finch", "Plover", "Lark", "Starling", "Dove", "Sparrow", "Thrush", "Oriole", "Warbler", "Avocet", "Egret", "Linnet", "Siskin", "Bunting"] },
  { is: /^(antigravity|gemini)/, maker: "Antigravity", birds: ["Kestrel", "Osprey", "Falcon", "Harrier", "Kite", "Buzzard", "Hawk", "Eagle", "Owl", "Peregrine", "Condor", "Goshawk"] },
  { is: /^grok/, maker: "Grok", birds: ["Raven", "Magpie", "Jay", "Rook", "Jackdaw", "Crow", "Chough", "Nutcracker", "Treepie", "Currawong"] },
  { is: /./, maker: "", birds: ["Puffin", "Tern", "Gannet", "Petrel", "Cormorant", "Curlew", "Sandpiper", "Pelican", "Albatross", "Skua", "Gull", "Grebe", "Dunlin", "Turnstone"] },
];

// agentParts reads a person's own agent: its bird, its client and whose it is. The number
// at the end of a client's name counts through the birds, so that one person's agents never
// share one, and where to start is by the person.
function agentParts(id) {
  const m = /^client:([^:]+):(.+)$/.exec(id || "");
  if (!m) return null;
  const [, base, n] = /^(.*?)(?:-(\d+))?$/.exec(m[1]), flock = FLOCKS.find((f) => f.is.test(base)), size = flock.birds.length;
  // Another maker's client starts by its name too: many of them share a list.
  let start = 0;
  for (const c of flock.maker ? m[2] : base + m[2]) start = (start * 31 + c.charCodeAt(0)) % size;
  const at = Math.max(0, Number(n || 1) - 1), round = Math.floor(at / size);
  return { name: flock.birds[(start + at) % size] + (round ? ` ${round + 1}` : ""), maker: flock.maker || base, client: m[1], of: m[2] };
}

// agentName names an agent; many says that others here go by the same name.
function agentName(id, many) {
  const p = agentParts(id);
  if (!p) return String(id || "").replace(/^agent:/, "");
  return p.of === viewer() ? "your " + p.name : many ? `${p.name} ${tail(p.of)}` : p.name;
}

// agentClient is what an agent is called where it runs, such as claude-code-2.
const agentClient = (id) => (agentParts(id) || { client: "" }).client;

// named puts the ids in a text of the desk's in words.
function named(s) {
  return String(s || "").replace(new RegExp(`client:[^:\\s]+:${UID}\\b`, "g"), (id) => agentName(id)).replace(new RegExp(`\\b${UID}\\b`, "g"), personName);
}

// begin starts a sentence with a name: an agent's own name stays as it is.
const begin = (name) => /^(you|your|someone)\b/.test(name) ? name[0].toUpperCase() + name.slice(1) : name;

// withoutIds drops the spec ids from the desk's words: a task has one newest
// spec, and a fake fix goes by its short name.
function withoutIds(s) {
  return named(s).replace(/[\w-]+-[0-9a-f]{16}\//g, "").replace(/,? [\w-]+-[0-9a-f]{16}\b,?/g, "");
}

// diffBox shows a patch with its added and removed lines colored.
function diffBox(patch) {
  return el("pre", { class: "code" }, patch.split("\n").map((l) => {
    const kind = /^(\+\+\+|---|diff |index |@@)/.test(l) ? "d-meta" : l[0] === "+" ? "d-add" : l[0] === "-" ? "d-del" : "";
    return el("span", { class: kind, text: l + "\n" });
  }));
}

// Two assistants can write the same patch: it is one wrong fix to read.
const once = (list, key) => list.filter((x, i) => list.findIndex((y) => key(y) === key(x)) === i);

// safeLink is an https link from the desk, or nothing.
function safeLink(u, text) {
  try { const x = new URL(u); if (x.protocol === "https:") return el("a", { href: x.href, rel: "noopener noreferrer", target: "_blank", text }); } catch { /* not a URL */ }
  return el("span", { class: "mono", text: u });
}

// copyButton copies what value gives. A page that follows a live feed draws
// itself again at any time, so what came of a copy is kept by its label.
const copied = new Map(); // label → {text, until}
function copyButton(label, value, done, cls) {
  const now = copied.get(label);
  const b = el("button", { class: cls || "btn pri", type: "button", "data-copy": label, text: now && now.until > Date.now() ? now.text : label });
  const say = (text) => { for (const x of document.querySelectorAll("button[data-copy]")) if (x.dataset.copy === label) x.textContent = text; };
  b.addEventListener("click", async () => {
    let text = done;
    try { await navigator.clipboard.writeText(value()); } catch { text = "Copy failed: select it by hand"; }
    copied.set(label, { text, until: Date.now() + 2500 });
    say(text);
    setTimeout(() => { if (copied.get(label).until <= Date.now()) say(label); }, 2600);
  });
  return b;
}

// fixText is what an attention says to do about it. Where that is to tell an
// agent something, the line stands by itself, with a button that copies it.
function fixText(a) {
  if (!a.tell) return a.fix;
  return [a.fix.replace(a.tell, "").trim(), tellLine(a.tell)];
}
function tellLine(tell) {
  return el("div", { class: "tell" }, el("code", { text: tell }), copyButton("Copy for your agent", () => tell, "Copied. Paste it to your agent.", "btn"));
}

const seatName = { house: "house agent", own: "own agent", person: "person" };

// The places in finished work that a review reads first, by the checker's
// names for why.
const placeText = { "fixed-value": "Compares with a fixed value", "rarely-needed": "Few fixes need this", "not-run": "No test runs this" };

// placeRow is one place: where, why, and its line of code. A place without
// code is a whole file.
function placeRow(p) {
  const at = p.path + (p.code ? `:${p.line}` + (p.endLine > p.line ? `-${p.endLine}` : "") : "");
  return el("div", { class: "place" }, p.link ? safeLink(p.link, at) : el("span", { class: "mono", text: at }),
    p.why && p.kind !== "not-run" ? el("span", { text: p.why }) : null, p.code ? el("code", { text: p.code }) : null);
}

// coverageBar shows how much of a change's new code the tests run.
function coverageBar(c) {
  if (!c || !(c.statements > 0)) return null;
  const bar = el("div", { class: "runbar", role: "img", "aria-label": `the tests run ${c.run} of ${c.statements} new statements` }, el("span", {}));
  bar.firstChild.style.width = (100 * c.run) / c.statements + "%";
  return bar;
}

// broughtText says what the checker made of the test that came with an
// objection to a change.
function broughtText(t) {
  const names = (t.tests || []).flatMap((p) => p.tests || []), detail = t.detail ? " " + withoutIds(t.detail) : "";
  if (t.result === "shown") return ["Its test shows it. ", (names.length ? `With this change, ${names.join(" and ")} ${names.length === 1 ? "fails" : "fail"} every time.` : "This change breaks something that worked before.") + detail];
  if (t.result === "not-shown") return ["Its test shows nothing wrong. ", detail.trim()];
  return ["It brought a test. ", "The checker hasn't tried it on this change yet."];
}

// readingRow is what an agent found when it read a change that passed: whether
// it objects, and why, and what a second agent makes of that. nameOf names an
// agent, and more is what goes below.
function readingRow(r, nameOf, more) {
  const name = nameOf(r), o = r.test && r.test.opinion;
  return el("div", { class: "banner reading " + (r.objects ? "err" : "info") },
    el("div", {}, el("b", { text: r.objects ? `${begin(name)} objects to this change.` : `${begin(name)} read this change and has no objection.` }), " ",
      el("span", { class: "muted", text: [r.model, r.at ? ago(r.at) : ""].filter(Boolean).join(" · ") })),
    r.says ? el("div", { class: "words", text: r.says }) : null,
    r.wroteTests ? el("div", { class: "muted", text: "It also wrote this change's tests, so it judges its own reading of the task." }) : null,
    r.test ? el("div", { class: "words" }, el("b", { text: broughtText(r.test)[0] }), broughtText(r.test)[1]) : null,
    o ? el("div", { class: "words opinion" }, el("div", {}, el("b", { text: `${begin(nameOf(o))} ${o.agrees ? "agrees with the objection." : "doesn't agree with the objection."}` }), " ",
      el("span", { class: "muted", text: [o.maker ? "made this change" : "", o.model, o.at ? ago(o.at) : ""].filter(Boolean).join(" · ") })), o.says) : null, more);
}

// startOf is the start of a long text, whole sentences where they are short enough.
function startOf(text) {
  const s = withoutIds(text).replace(/\s+/g, " ").trim();
  if (s.length <= 420) return s;
  const cut = s.slice(0, 420), end = Math.max(-1, ...[...cut.matchAll(/\.(?=\s[A-Z])/g)].map((m) => m.index));
  return end > 90 ? cut.slice(0, end + 1) : cut.slice(0, cut.lastIndexOf(" ")) + " …";
}

// proven is the objections among what readers said of a change that a failing test
// proved and that no second agent judged.
const proven = (readings) => (readings || []).filter((r) => r.objects && r.test && r.test.result === "shown" && !r.test.opinion);

// faultIn is the part of a reader's note that tells of the fault: many start with what they
// read and how.
function faultIn(says) {
  const s = withoutIds(says).replace(/\s+/g, " ").trim(), turn = s.search(/\b(However, |One (bug|fault|problem)\b)/);
  const rest = turn > 0 ? s.slice(turn).replace(/^However, /, "") : s.replace(/^((I )?(read|checked|reviewed)\b.*?\. )+(?=[A-Z])/i, "");
  return startOf(rest[0].toUpperCase() + rest.slice(1));
}

// wantsNote shows what a person asked for, in their words.
function wantsNote(t) {
  return t.wants ? el("div", { class: "fact" }, el("b", { text: "What was asked for" }), el("div", { class: "words", text: t.wants })) : null;
}

// whyEmpty says why a side of a change's demo has nothing to see, or not all of it.
function whyEmpty(s) {
  return s.result === "timeout" ? "It didn't come to an end in time." : s.printed ? "" :
    s.result === "build-failed" ? "Not possible: the code that it uses isn't there." : "It printed nothing.";
}

// shownSide is one side of a change's demo: what its test printed, as plain
// text, with the lines that the other side doesn't have set apart.
function shownSide(name, s, other) {
  const has = new Set(other && other.printed ? other.printed.split("\n") : []);
  const why = whyEmpty(s);
  return el("div", { class: "side" }, el("b", { text: name }),
    s.printed ? el("pre", { class: "code", tabindex: "0", "aria-label": name },
      s.printed.split("\n").map((l) => el("span", { class: has.size && l.trim() && !has.has(l) ? "line differs" : "line", text: l + "\n" })),
      s.cut ? el("span", { class: "line", text: "…\n" }) : null) : null,
    why ? el("p", { class: "muted", text: why }) : null);
}
