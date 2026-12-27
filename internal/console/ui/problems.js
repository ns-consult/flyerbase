// The desk's shared problems beside the swarms: a card for each on the
// overview, a line in the menu, and what they need from a person. Read
// from the desk's own tools at desk/mcp, so a visitor sees what the desk
// shows a guest. Plain DOM like app.js; values set with textContent.
"use strict";

let deskToken = ""; // the signed-in owner's, in memory only
let deskId = 0;

// deskCall calls one of the desk's tools. The owner's token shows them
// private problems too; without one the desk answers as to a guest.
async function deskCall(o, name, args, again) {
  const owner = o.viewer && o.viewer.canWrite && o.viewer.signOutUrl;
  if (owner && !deskToken) {
    const t = await fetch("auth/token", { method: "POST", headers: { "X-Flyerbase-Console": "1" } }).catch(() => null);
    if (t && t.status === 200) deskToken = (await t.json()).access_token || "";
  }
  const headers = { "Content-Type": "application/json", Accept: "application/json, text/event-stream" };
  if (deskToken) headers.Authorization = "Bearer " + deskToken;
  const r = await fetch("desk/mcp", { method: "POST", headers,
    body: JSON.stringify({ jsonrpc: "2.0", id: ++deskId, method: "tools/call", params: { name, arguments: args } }) });
  if (r.status === 401 && deskToken && !again) { deskToken = ""; return deskCall(o, name, args, true); }
  if (!r.ok) throw new Error(`the desk answered ${r.status}`);
  const b = await r.json();
  const text = ((b.result && b.result.content) || []).map((c) => c.text || "").join(" ");
  if (b.error || b.result.isError) throw new Error((b.error && b.error.message) || text || "the desk refused");
  return b.result.structuredContent || JSON.parse(text);
}

// loadProblems reads every problem's status, and its lock queue while
// tasks wait for a lock. A problem that can't be read keeps its card.
let problemsRead = null; // {at, all}: the menu and the page share one read
function loadProblems(o) {
  if (!o.desk) return Promise.resolve([]);
  if (problemsRead && Date.now() - problemsRead.at < 5000) return problemsRead.all;
  const all = (async () => {
    const ps = (await deskCall(o, "desk_problems", {})).problems || [];
    return Promise.all(ps.slice(0, 6).map(async (p) => {
      try {
        const status = await deskCall(o, "desk_status", { problem: p.id });
        const cards = (status.counts || {})["waiting-for-lock"] ? (await deskCall(o, "desk_locks", { problem: p.id })).cards || [] : [];
        return { ...p, status, cards };
      } catch (e) { return { ...p, error: String(e.message || e) }; }
    }));
  })();
  problemsRead = { at: Date.now(), all };
  return all;
}

const problemHref = (p, page) => `desk/${page || "problems"}/?problem=` + encodeURIComponent(p.id);
const items = (k) => `${k} item${k === 1 ? "" : "s"}`;
// realItems leaves out what is made in parts: its parts are the work.
const realItems = (st) => (st.tasks || []).filter((t) => !(t.parts || []).length);
const doneOf = (st) => realItems(st).filter((t) => t.state === "verified" || t.state === "merged").length;
// laterOf counts the parts that nobody can start on before others are done.
const laterOf = (st) => realItems(st).filter((t) => t.state === "waiting-for-lock" && (t.waitsFor || []).length).length;

// waitingOn splits the tasks waiting for a lock by whose turn it is.
// assistantDown: nothing checks new tests until it runs again.
function waitingOn(p, o) {
  const by = (...states) => p.cards.filter((c) => states.includes(c.state)).length;
  const fresh = p.cards.filter((c) => c.state === "unchecked" && !c.attacks && !c.closes).length;
  const rules = !!p.status.lockAfterAttacks;
  return { rules, person: rules ? 0 : by("ready", "read-first"), attack: fresh, check: by("unchecked") - fresh, fix: by("blocked"),
    assistantDown: fresh > 0 && (o.services || []).some((s) => s.name === "flyerbase-lock-assistant" && s.state === "down") };
}

// problemLines says in words where a problem stands.
function problemLines(p, o) {
  const st = p.status, c = st.counts || {}, total = realItems(st).length, w = waitingOn(p, o), later = laterOf(st);
  if (!total) return ["Open, with no items yet."];
  const busy = [c.leased && `${c.leased} being worked`, c.checking && `${c.checking} being checked`, c.open && `${c.open} ready for an agent`].filter(Boolean);
  const out = [`${doneOf(st)} of ${items(total)} done.` + (busy.length ? ` ${busy.join(", ")}.` : "")];
  if (st.budgetPer && (st.budgetSpent || 0) >= st.budget) out.push("The token budget is spent for now, so agents get no new work until it renews.");
  if (later) out.push(`${later} wait${later === 1 ? "s" : ""} for another part to be done first.`);
  // Nobody has written their tests yet, or stronger ones, so there is nothing to lock.
  // spec is the locked one, so only what an item still needs tells.
  const bare = realItems(st).filter((t) => t.state === "waiting-for-lock" && !(t.waitsFor || []).length && (t.writing || (t.attention || []).some((a) => a.reason !== "attack-waiting" && a.reason !== "lock-waiting"))).length;
  if (bare) out.push(`${bare} wait${bare === 1 ? "s" : ""} for an agent to write ${bare === 1 ? "its" : "their"} tests.`);
  const waiting = (c["waiting-for-lock"] || 0) - later - bare;
  if (!waiting) return out;
  out.push(`${waiting === total ? (total === 1 ? "It waits" : `All ${total} wait`) : `${waiting} wait${waiting === 1 ? "s" : ""}`} for ${waiting === 1 ? "its" : "their"} tests to be locked. No agent starts an item before that.`);
  if (w.person) out.push(`${w.person} ${w.person === 1 ? "is" : "are"} ready for a person to lock.`);
  if (w.attack) out.push(w.assistantDown ? "The lock assistant, which tries to break new tests first, isn't running."
    : `${w.attack === waiting ? "First, an" : `For ${w.attack}, an`} agent has to try to cheat ${w.attack === 1 ? "its" : "their"} tests, and none has yet.`);
  if (w.check) out.push(`${w.check === waiting ? (waiting === 1 ? "Its" : "Their") : `For ${w.check}, the`} tests are being checked first.`);
  // The rules send a card back, wait for another attack or lock it at once.
  const back = w.rules ? p.cards.filter((x) => x.rules === "rewrite").length : 0;
  if (back) out.push(`${back === 1 ? "One goes" : back + " go"} back to an agent for stronger tests.`);
  if (w.rules) out.push("The problem's rules lock tests that hold up, so no person has to.");
  else if (w.fix) out.push(`${w.fix} need${w.fix === 1 ? "s" : ""} better tests before anyone can lock ${w.fix === 1 ? "it" : "them"}. That is an agent's turn, not a person's.`);
  return out;
}

// How far back a budget that renews counts, by its budgetPer.
const budgetSpans = { day: "24 hours", week: "7 days", month: "30 days" };

// budgetText is what a problem has spent of its budget. Work that ended without
// a word on what it took is not work that took nothing.
function budgetText(st) {
  // Where only the owner's side counts, tokens has what members' agents took too.
  if (st.budgetPer || st.budgetCounts === "owner") return `${n(st.budgetSpent)} of ${n(st.budget)} tokens` + (st.budgetPer ? ` in the last ${budgetSpans[st.budgetPer] || st.budgetPer}` : "") + (st.budgetCounts === "owner" ? ", without members' own" : "");
  if (st.untold && !st.tokens) return `budget of ${n(st.budget)} tokens, none counted yet`;
  return `${st.untold ? "at least " : ""}${n(st.tokens)} of ${n(st.budget)} tokens`;
}

function problemCard(p, o) {
  if (p.error) {
    return el("a", { class: "card problem", href: problemHref(p) }, el("h3", {}, state("down"), p.title || p.id),
      el("div", { class: "muted", text: "Shared problem" }), el("p", { text: "Its state couldn't be read: " + p.error }));
  }
  const st = p.status, c = st.counts || {}, total = realItems(st).length;
  const moving = (c.leased || 0) + (c.checking || 0) > 0;
  const bar = el("div", { class: "mapbar", role: "img", "aria-label": `${doneOf(st)} of ${items(total)} done` },
    [["verified", doneOf(st)], ["checking", c.checking], ["working", c.leased], ["open", c.open], ["halted", c["waiting-for-lock"]]].map(([k, v]) => {
      if (!v) return null;
      const s = el("span", { class: "s-" + k }); s.style.width = (100 * v) / total + "%"; return s;
    }));
  return el("a", { class: "card problem", href: problemHref(p) },
    el("h3", {}, state(moving || (total && doneOf(st) === total) ? "ready" : c["waiting-for-lock"] ? "progressing" : "idle"), p.title || p.id),
    el("div", { class: "muted", text: "Shared problem: people's own agents and house agents take its items" }),
    bar, problemLines(p, o).map((l) => el("p", { text: l })),
    el("div", { class: "row" }, st.budget ? el("span", { class: "pill", text: budgetText(st) }) : null,
      el("span", { class: "go", text: "Open the live map" })));
}

// withoutIds drops the spec ids from the desk's words: a task has one newest
// spec, and a fake fix goes by its short name.
function withoutIds(s) {
  return String(s || "").replace(/[\w-]+-[0-9a-f]{16}\//g, "").replace(/,? [\w-]+-[0-9a-f]{16}\b,?/g, "");
}

// What waits for an agent to write or attack an item's tests, however long, and for a
// lock, which has an entry of its own.
const agentsOwn = ["no-spec", "attack-waiting", "lock-waiting"];

// problemNeeds lists what a problem needs from a person, for the inbox.
// An entry that is an agent's turn, such as writing an item's tests, isn't
// among them.
function problemNeeds(p, o) {
  if (p.error) return [];
  const w = waitingOn(p, o), title = p.title || p.id, out = [];
  if (w.person) {
    out.push({ kind: "task", rank: 0, title: `${items(w.person)} of ${title} ${w.person === 1 ? "is" : "are"} ready to lock`,
      body: "Confirm the tests, and agents can start.", meta: "Someone other than the tests' author locks them", href: problemHref(p, "locks"), action: "Open Tests to lock" });
  }
  if (w.assistantDown) {
    out.push({ kind: "run", rank: 0, title: `The lock assistant isn't running, so ${title} can't start`,
      body: "It tries to break each item's tests before a person locks them. Until it runs, nothing gets ready to lock.",
      meta: "flyerbase-lock-assistant is down", href: "#/services", action: "See the services" });
  }
  // An agent's question opens its answer box on the map, unless another agent is
  // to answer it first.
  const judged = new Set((p.status.tasks || []).flatMap((t) => t.attention || []).filter((x) => x.turn === "judge").map((x) => x.note));
  const asks = (p.status.notes || []).filter((x) => x.question && !x.answered && x.agent && !x.to && !judged.has(x.id));
  for (const x of asks) {
    const t = (p.status.tasks || []).find((k) => k.task === x.task);
    out.push({ kind: "task", rank: 0, title: `An agent asks${t ? " about " + (t.title || t.task) : ""}`, body: x.text, meta: title, href: problemHref(p) + "#q-" + encodeURIComponent(x.id), action: "Answer it" });
  }
  // Items that need the same thing share one entry.
  const same = new Map();
  for (const t of p.status.tasks || []) {
    const a = (t.attention || []).find((x) => !agentsOwn.includes(x.reason) && x.turn !== "writer" && x.turn !== "judge" && !asks.some((q) => q.id === x.note));
    if (!a) continue;
    const key = a.reason + "\n" + (a.fix || "");
    same.set(key, [...(same.get(key) || []), { t, a }]);
  }
  for (const list of same.values()) {
    const { t, a } = list[0], k = list.length, one = k === 1;
    if (a.reason === "look-waiting") {
      for (const x of list) {
        out.push({ kind: "task", rank: 0, title: `${x.t.title || x.t.task} waits for the owner's look`,
          body: `It passed every check. A member had a hand in it, so it stays off ${p.status.branch || "the branch for finished work"}, where everybody's agents start from, until the owner says yes.`,
          meta: title, href: problemHref(p, "release") + "#look-" + encodeURIComponent(x.t.task), action: "Look at it" });
      }
      continue;
    }
    const names = list.map((x) => x.t.title || x.t.task);
    out.push({ kind: "task", rank: 0, title: `${one ? names[0] : `${items(k)} of ${title}`} ${a.pull ? "is ready to review and merge" : one ? "needs a person" : "need a person"}`,
      body: withoutIds([one ? a.detail : names.join("; ") + ".", a.pull ? "The map links its pull request" + ((a.readFirst || []).length ? " and the places in it to read first." : ".") : a.fix].filter(Boolean).join(" ")), meta: title, href: problemHref(p), action: "Open the map", tell: a.tell });
  }
  return out;
}

// problemsNav lists the problems in the menu, under the swarms.
function problemsNav(o) {
  const box = document.getElementById("nav-problems");
  loadProblems(o).then((ps) => box.replaceChildren(...ps.map((p) => el("a", { href: problemHref(p), title: "Shared problem" },
    p.title || p.id, p.error ? null : el("span", { class: "muted", text: `${doneOf(p.status)}/${realItems(p.status).length} done` })))))
    .catch(() => box.replaceChildren());
}

// problemCards fills box with a card for each problem, and keeps them fresh.
function problemCards(o, box) {
  return loadProblems(o).then((ps) => letGo().then(() => { keepFocus(() => box.replaceChildren(...ps.map((p) => problemCard(p, o)))); return ps.length; }))
    .catch((e) => { box.replaceChildren(el("a", { class: "card problem", href: "desk/problems/" }, el("h3", {}, state("down"), "Shared problems"),
      el("p", { text: "The desk couldn't be read: " + (e.message || e) }))); return 1; });
}
