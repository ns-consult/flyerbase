// The lock queue page. It reads the queue with desk_locks, a card with
// desk_card, and locks with desk_confirm: the desk's own MCP tools, called
// as plain JSON-RPC POSTs with the person's token. Every value from the
// desk is set with textContent.
"use strict";

const TOKEN = "flyerbase.locks.token", REFRESH = "flyerbase.locks.refresh";
let config = {}, tools = new Set(), problems = [], problem = "", queue = null, error = "", done = "";
// Kept across refreshes, by card id.
const picked = new Map(), opened = new Map(), views = new Map(), showing = new Map();
let busy = false, note = "";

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

async function refresh() {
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
  if (!r.ok) { error = "Sign-in failed: " + (b.error_description || r.status); render(); return; }
  sessionStorage.setItem(TOKEN, b.access_token);
  if (b.refresh_token) sessionStorage.setItem(REFRESH, b.refresh_token);
  await start();
}

function signOut() {
  sessionStorage.removeItem(TOKEN); sessionStorage.removeItem(REFRESH);
  if (window.google && google.accounts) google.accounts.id.disableAutoSelect();
  start();
}

function renderWho() {
  const box = document.getElementById("who");
  if (sessionStorage.getItem(TOKEN)) {
    box.replaceChildren(el("span", { text: tools.has("desk_confirm") ? "Signed in. You can lock specs." : "Signed in with a token that can't lock (an agent's?)." }),
      el("button", { class: "btn", type: "button", text: "Sign out", onclick: signOut }));
    return;
  }
  const paste = el("input", { type: "password", placeholder: "or paste your Flyerbase token", "aria-label": "Flyerbase token", autocomplete: "off" });
  paste.addEventListener("change", () => { if (paste.value.trim()) { sessionStorage.setItem(TOKEN, paste.value.trim()); start(); } });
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

// What the page shows for each queue state, in the queue's order.
const stateLabel = { ready: "ready", "read-first": "read first", blocked: "can't lock yet", unchecked: "being checked" };

function cardsIn(state) { return (queue ? queue.cards : []).filter((c) => c.state === state); }
const canLock = () => tools.has("desk_confirm");

async function confirm(cards) {
  busy = true; error = ""; render();
  try {
    const r = await call("desk_confirm", { problem, cards, ...(note.trim() ? { note: note.trim() } : {}) });
    const n = (r.locks || []).length, a = (r.already || []).length;
    done = `${n} spec${n === 1 ? "" : "s"} locked${a ? `, ${a} you had already locked` : ""}. Agents can start on ${n === 1 ? "it" : "them"} now.`;
    for (const c of cards) picked.delete(c.card);
    await load();
  } catch (e) { error = "Nothing was locked: " + e.message; }
  busy = false; render();
}

// view reads a card in full once; asking again while it loads waits for
// the same read.
const loading = new Map();
async function view(card) {
  if (views.has(card)) return views.get(card);
  if (!loading.has(card)) loading.set(card, call("desk_card", { card }).then((v) => { views.set(card, v); return v; }).finally(() => loading.delete(card)));
  return loading.get(card);
}

function readyBox() {
  const list = cardsIn("ready");
  if (!list.length) return null;
  const chosen = list.filter((c) => picked.get(c.card) !== false && !c.yours);
  const head = el("div", { class: "cardhead" },
    el("div", {}, el("h2", { text: "Ready to lock together" }), el("span", { class: "muted", text: "low risk, no findings" })),
    canLock() ? el("button", { class: "btn pri", type: "button", disabled: busy || !chosen.length,
      text: chosen.length ? `Lock ${chosen.length} spec${chosen.length > 1 ? "s" : ""}` : "Pick specs to lock",
      onclick: () => confirm(chosen.map((c) => ({ card: c.card, cardHash: c.hash }))) }) : el("span", { class: "chip", text: "Only a signed-in person locks" }));
  return el("section", { class: "card" }, head, list.map((c) => {
    const on = picked.get(c.card) !== false && !c.yours;
    return el("div", { class: "row" },
      canLock() && el("button", { class: "tick", type: "button", "aria-pressed": on ? "true" : "false", disabled: c.yours || busy,
        "aria-label": (on ? "Leave out " : "Include ") + (c.taskTitle || c.task), text: on ? "✓" : "",
        onclick: () => { picked.set(c.card, !on); render(); } }),
      el("div", { class: "body" }, el("b", { text: c.taskTitle || c.task }),
        el("span", { class: "muted", text: proofLine(c) }),
        c.yours ? el("span", { class: "chip yours", text: "You wrote this; someone else locks it" }) : null,
        c.summary ? el("details", {}, el("summary", { text: "The whole card" }), el("pre", { class: "summary", text: c.summary })) : null),
      el("span", { class: "meta", text: [c.testFiles ? `${c.testFiles.length} test file${c.testFiles.length > 1 ? "s" : ""}` : "", c.agent ? `drafted by ${c.agent}` : ""].filter(Boolean).join(" · ") }));
  }));
}

function proofLine(c) {
  return [c.attacks ? `survived ${c.attacks} attack${c.attacks > 1 ? "s" : ""} by a lock assistant` : "", c.warnings ? `${c.warnings} warning${c.warnings > 1 ? "s" : ""}` : "no findings", c.since ? "checked " + ago(c.since) : ""].filter(Boolean).join(" · ");
}

function ago(t) {
  const s = Math.round((Date.now() - new Date(t)) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return Math.round(s / 60) + "m ago";
  if (s < 86400) return Math.round(s / 3600) + "h ago";
  return Math.round(s / 86400) + "d ago";
}

// facts sums up what the spec check proved, from the card's body.
function facts(b) {
  const tests = b.tests || [], fakes = b.fakes || [];
  const failed = tests.filter((t) => (t.results || []).every((r) => r === "fail")).length;
  const caught = fakes.filter((f) => f.caught).length;
  return el("div", { class: "facts" },
    el("div", { class: "fact" }, el("b", { text: "Fails on main" }), `${failed} of ${tests.length} tests, every one of ${b.runs || 0} runs`),
    el("div", { class: "fact" }, el("b", { text: "Fake fixes caught" }), fakes.length ? `${caught} of ${fakes.length}` : "none tried"),
    el("div", { class: "fact" }, el("b", { text: "Clauses with a test" }), `${(b.clauses || []).filter((c) => (c.tests || []).length).length} of ${(b.clauses || []).length}`),
    el("div", { class: "fact" }, el("b", { text: "Allowed paths" }), (b.allowedPaths || []).join(", ") || "any"));
}

function runsOf(results) {
  return el("span", { class: "runs", "aria-label": results.join(", ") }, results.map((r) => el("span", { class: "r-" + r, title: r })));
}

function readFirstBox(c) {
  const v = views.get(c.card), seen = opened.get(c.card) || new Set();
  const files = v ? v.files || [] : [];
  const left = files.filter((f) => !seen.has(f.opened)).length;
  const shown = files.find((f) => f.opened === showing.get(c.card));
  const head = el("div", { class: "cardhead" },
    el("div", {}, el("h2", { text: c.taskTitle || c.task }),
      el("div", { class: "chips" }, el("span", { class: "chip high", text: (c.risk || "high") + " risk" }), (c.areas || []).map((a) => el("span", { class: "chip", text: a })),
        c.yours ? el("span", { class: "chip yours", text: "You wrote this; someone else locks it" }) : null)),
    canLock() && v ? el("button", { class: "btn pri", type: "button", disabled: busy || left > 0 || c.yours,
      text: left ? `Open ${left} more file${left > 1 ? "s" : ""} to lock` : "Lock this spec",
      onclick: () => confirm([{ card: c.card, cardHash: v.hash, opened: [...seen] }]) }) : null);
  const box = el("section", { class: "card risky" }, head);
  if (!v) {
    box.append(el("p", { class: "muted", text: "A risky spec: read its tests before you lock it." }),
      el("div", {}, el("button", { class: "btn", type: "button", text: "Read the tests", onclick: async () => {
        try { await view(c.card); } catch (e) { error = e.message; } render(); } })));
    return box;
  }
  const b = v.body || {};
  box.append(
    (b.risk && b.risk.reasons || []).length ? el("ul", {}, b.risk.reasons.map((r) => el("li", { text: r }))) : null,
    b.objective ? el("p", { text: b.objective }) : null,
    facts(b),
    el("div", { class: "files", "aria-label": "Test files" }, files.map((f) => el("button", {
      class: "file" + (seen.has(f.opened) ? " seen" : ""), type: "button", "aria-pressed": showing.get(c.card) === f.opened ? "true" : "false",
      text: (seen.has(f.opened) ? "✓ " : "○ ") + f.path,
      onclick: () => { const s = new Set(seen); s.add(f.opened); opened.set(c.card, s); showing.set(c.card, showing.get(c.card) === f.opened ? "" : f.opened); render(); } }))),
    shown ? el("pre", { class: "code", text: shown.content }) : null,
    left && canLock() ? el("p", { class: "hint", text: "The desk refuses this lock until you have opened every test file." }) : null);
  return box;
}

function blockedBox() {
  const list = cardsIn("blocked");
  if (!list.length) return null;
  return el("section", { class: "card" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Can't lock yet" }), el("span", { class: "muted", text: "the spec check found a problem; each comes with a fix" }))),
    list.map((c) => {
      const v = views.get(c.card);
      if (!v) view(c.card).then(render).catch(() => {});
      const fs = v ? (v.body.findings || []).slice().sort((a, b) => b.blocks - a.blocks) : [];
      const tests = v ? (v.body.tests || []).filter((t) => (t.results || []).some((r) => r !== "fail")) : [];
      return el("div", { class: "row" }, el("div", { class: "body" },
        el("b", { text: c.taskTitle || c.task }),
        v ? null : el("span", { class: "muted", text: `${c.blocking} blocking finding${c.blocking > 1 ? "s" : ""}` }),
        fs.map((f) => el("div", { class: "finding" },
          el("div", {}, el("span", { class: f.blocks ? "chip warn" : "chip", text: f.kind }), f.subject ? el("span", { class: "mono", text: " " + f.subject }) : null),
          el("span", { text: f.detail }), el("span", { class: "fix" }, el("b", { text: "Fix:" }), f.fix))),
        tests.map((t) => el("div", { class: "muted" }, `${t.test} on main (green: failed, as it should)`, runsOf(t.results || []))),
        el("span", { class: "muted", text: "A new version of the spec comes back through this queue." })));
    }));
}

// uncheckedLine says what an unchecked spec waits for: a lock assistant
// to attack it first, then the checker to write its card.
function uncheckedLine(c) {
  if (!c.attacks) return `waiting for a lock assistant since ${ago(c.since)}`;
  return `attacked ${c.attacks} time${c.attacks > 1 ? "s" : ""}, waiting for the spec check to write its card`;
}

function uncheckedBox() {
  const list = cardsIn("unchecked");
  if (!list.length) return null;
  return el("section", { class: "card" }, el("h2", { text: "Being checked" }),
    list.map((c) => el("div", { class: "waiting" }, el("span", { class: "dot d-unchecked" }),
      el("span", {}, el("b", { text: c.taskTitle || c.task }), " · " + uncheckedLine(c)))));
}

function render() {
  renderWho();
  const main = document.getElementById("main");
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); reset(); load().then(render); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const title = (problems.find((p) => p.id === problem) || {}).title || problem;
  const counts = ["ready", "read-first", "blocked", "unchecked"].map((s) => [s, cardsIn(s).length]);
  main.replaceChildren(...[
    el("div", {}, el("span", { class: "muted", text: title }), " ", pick),
    el("h1", { text: "Tests to lock" }),
    el("p", { class: "intro", text: "Agents work unsupervised once a spec is locked, so a person who didn't write it confirms it first. The spec check already ran each test against main, against fake fixes, and over and over. Safe ones lock together; risky ones need you to read the tests." }),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    done ? el("div", { class: "banner ok", role: "status", text: done }) : null,
    queue ? el("div", { class: "stats" }, counts.map(([s, n]) => el("div", { class: "stat" }, el("span", { class: "dot d-" + s }), el("b", { text: n }), el("span", { class: "muted", text: stateLabel[s] })))) : null,
    queue && !queue.cards.length ? el("div", { class: "banner info", text: "Nothing is waiting for a lock." }) : null,
    canLock() && queue && queue.cards.some((c) => c.state === "ready" || c.state === "read-first") ?
      el("label", { class: "muted" }, "A note on each lock (optional)", el("textarea", { rows: 1, maxlength: 200, text: note, oninput: (e) => { note = e.target.value; } })) : null,
    readyBox(), cardsIn("read-first").map(readFirstBox), blockedBox(), uncheckedBox()].flat().filter((x) => x != null && x !== false));
}

function reset() { queue = null; done = ""; error = ""; views.clear(); }

async function load() {
  if (!problem) return;
  try { queue = await call("desk_locks", { problem }); error = ""; }
  catch (e) { error = e.message; }
}

async function start() {
  error = "";
  try {
    const list = await rpc("tools/list", {});
    tools = new Set((list.tools || []).map((t) => t.name));
    problems = (await call("desk_problems", {})).problems || [];
  } catch (e) { error = e.message; problems = []; }
  const want = new URLSearchParams(location.search).get("problem");
  problem = (problems.find((p) => p.id === want) || problems[0] || {}).id || want || "";
  reset();
  await load();
  render();
}

addEventListener("DOMContentLoaded", async () => {
  try { config = await (await fetch("config.json")).json(); } catch { config = {}; }
  await start();
  // The queue moves as the checker writes cards and others lock: read it
  // again now and then, keeping what you picked and opened.
  setInterval(async () => { if (!busy && document.visibilityState === "visible") { await load(); render(); } }, 20000);
});
