// The agents strip on the problem page: where each agent is, what it asks,
// and a box to answer or write to it. The desk notes by itself what an agent
// does (agents); what agents and people write are its notes. An agent finds
// its answer there, so nobody has to carry messages.
// Uses ../shared/common.js, and status, problem and render from problem.js.
"use strict";

// What the reader is writing, by who or what it is for: {text, open, busy,
// error}. Kept here, since the live feed draws the page again at any time.
const drafts = new Map();
const allNotes = new Set(); // agents whose whole conversation is open
let feedAgents = null; // the live feed's agents, by id
const LAST_NOTES = 3;

function draftOf(key) {
  if (!drafts.has(key)) drafts.set(key, { text: "", open: false, busy: false, error: "" });
  return drafts.get(key);
}

const agentId = (a) => a.id || a.agent || a.holder;

// clock is a time of day in the reader's own zone, with the day when it isn't
// today's.
function clock(t) {
  const d = new Date(t), time = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  return d.toDateString() === new Date().toDateString() ? time : `${d.toLocaleDateString([], { month: "short", day: "numeric" })}, ${time}`;
}

// agentsNow is every agent as the status has it, with what the live feed says
// it does now. The feed can know one that the status doesn't yet.
function agentsNow(s) {
  const list = (s.agents || []).map((a) => ({ ...a }));
  if (live && feedAgents) {
    for (const [id, f] of Object.entries(feedAgents)) {
      const a = list.find((x) => agentId(x) === id);
      if (a) Object.assign(a, { doing: f.doing, task: f.task, since: f.since, until: f.until });
      else if (f.holder) list.push({ ...f, id });
    }
  }
  return list;
}

function taskTitle(s, id) { const t = s.tasks.find((x) => x.task === id); return t ? t.title || t.task : id; }

const didText = {
  "took-task": "took", "handed-in": "handed in", "gave-back": "gave back", "took-tests": "took the tests of", attacked: "attacked the tests of",
  lapsed: "ran out of time on", "found-no-task": "found no task to do", "found-no-tests": "found no tests to attack", "found-no-work": "found nothing to do", "found-no-item": "found no item to write tests for", looked: "read the board",
  "took-change": "started to read the change for", read: "read the change for", "took-objection": "started to judge an objection to the change for", judged: "judged an objection to the change for",
  "took-split": "started to judge the parts of", "judged-split": "judged the parts of", "took-item": "started on the tests of", published: "wrote the tests of", "took-idea": "started on a draft of somebody's idea", "drafted-idea": "wrote a draft of somebody's idea",
};

// waitsOn is what an agent that does nothing now has out with others: items whose tests
// it wrote and nobody attacked yet, and what of its work the checker has still to look at.
function waitsOn(s, a) {
  const mine = (x) => !!x && x.agent === a.agent && x.holder === a.holder, tests = [], checks = [];
  for (const c of s.cards || []) {
    if (c.state === "unchecked" && mine({ agent: c.agent, holder: c.writer })) (c.attacks > 0 || c.closes ? checks : tests).push(c.task);
  }
  for (const t of s.tasks) if (t.state === "checking" && mine((t.attempts || []).slice(-1)[0]) && !checks.includes(t.task)) checks.push(t.task);
  const of = (list) => list.length === 1 ? taskTitle(s, list[0]) : `${list.length} items`;
  return !tests.length && !checks.length ? null : {
    short: tests.length ? "waits for attacks" : "waits for the checker",
    text: "waits " + [tests.length ? `for the attacks on the tests that it wrote for ${of(tests)}` : "", checks.length ? `for the checker to look at its work on ${of(checks)}` : ""].filter(Boolean).join(", and ") };
}

// whereItIs puts in words what an agent does, or what it did last.
function whereItIs(s, a) {
  const on = a.task ? taskTitle(s, a.task) : "", since = a.since ? ` since ${clock(a.since)}` : "";
  const now = {
    working: `is working on ${on || "a task"}${since}`, attacking: `is attacking the tests of ${on || "a task"}${since}`,
    "writing-tests": `is writing the tests of ${on || "an item"}${since}`,
    "judging-split": `is judging the parts that another agent would make of ${on || "an item"}${since}`,
    judging: `is judging an objection to the change for ${on || "a task"}${since}`,
    "drafting-idea": `is writing a draft of somebody's idea${since}`,
    reading: `is reading the change for ${on || "a task"}${since}`,
    "waiting-for-task": `is waiting for a task${since}`, "waiting-for-work": `is waiting for work${since}`, "waiting-for-item": `is waiting for an item to write tests for${since}`, "waiting-for-tests": `is waiting for tests to attack${since}`,
  }[a.doing];
  if (now) return now + (a.until && a.doing.startsWith("waiting") ? `, until ${clock(a.until)}` : "") + ".";
  const waits = waitsOn(s, a);
  if (waits) return `${waits.text}. It was last seen at ${clock(a.seen || (a.last && a.last.at) || Date.now())}.`;
  const l = a.last, did = l && didText[l.did];
  const after = did ? `, after it ${did}${l.task ? " " + taskTitle(s, l.task) : ""}` : "";
  return `isn't doing anything now. It was last seen at ${clock(a.seen || (l && l.at) || Date.now())}${after}.`;
}

// canSay says whether to offer writing: to a person who works on the problem.
function canSay() {
  const p = problems.find((x) => x.id === problem);
  return tools.has("desk_say") && !!p && !!p.works;
}

// mayTell says whether the reader may answer holder's agent or write to it: the
// problem's owner may, and the person whom the agent works for.
function mayTell(holder) {
  const p = problems.find((x) => x.id === problem);
  return canSay() && (!!p.owns || (!!holder && holder === viewer()));
}

// closeAsk closes a question without an answer.
async function closeAsk(s, n) {
  const d = draftOf("answer-" + n.id);
  d.busy = true; d.error = ""; render();
  try {
    await call("desk_say", { problem: s.problem, closes: n.id });
    drafts.delete("answer-" + n.id);
    await reload();
  } catch (e) { d.error = e.message; d.busy = false; }
  render();
}

// sayBox is a text box and its button. key keeps what is typed, and args are
// what desk_say takes besides the text.
function sayBox(s, key, label, button, args, extra) {
  const d = draftOf(key);
  const go = el("button", { class: "btn pri", type: "button", text: d.busy ? "Sending…" : button, onclick: async () => {
    d.busy = true; d.error = ""; render();
    try {
      await call("desk_say", { problem: s.problem, text: d.text.trim(), ...args });
      drafts.delete(key);
      await reload();
    } catch (e) { d.error = e.message; d.busy = false; }
    render();
  } });
  const ready = () => { go.disabled = d.busy || !d.text.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("textarea", { rows: 2, maxlength: 1000, "aria-label": label, placeholder: label, "data-keep": "say-" + key, disabled: d.busy, text: d.text, oninput: (e) => { d.text = e.target.value; ready(); } }),
    d.error ? el("div", { class: "banner err", role: "alert", text: d.error }) : null,
    el("div", { class: "chips" }, go, extra, s.visibility === "public" ? el("span", { class: "muted", text: "Anyone can read what you write here." }) : null));
}

const openQuestions = (s) => (s.notes || []).filter((n) => n.question && !n.answered);
const writer = (n) => who({ holder: n.holder, agent: n.agent });

// mayAnswer says whether the reader may answer a question. A person's question
// is for everyone who works on the problem, an agent's for those it heeds.
const mayAnswer = (n) => n.agent ? mayTell(n.holder) : canSay();

// questionBox is an open question, with a box to answer it.
function questionBox(s, n) {
  const big = askedParts(s, n);
  const to = n.to && agentsNow(s).find((a) => agentId(a) === n.to);
  return el("div", { class: "question", id: "q-" + n.id },
    el("div", {}, el("b", { text: `${begin(writer(n))} asks${to ? " " + who(to) : ""}` }), el("span", { class: "muted", text: `${n.task ? " about " + taskTitle(s, n.task) : ""} · ${ago(n.at)}` })),
    big ? partsAsk(s, n, big) : el("div", { class: "said", text: n.text }),
    mayAnswer(n) ? sayBox(s, "answer-" + n.id, big ? "Or say what should be different" : "Your answer", "Send answer", { answers: n.id, ...(n.task ? { task: n.task } : {}) },
      mayTell(n.holder) ? el("button", { class: "btn", type: "button", disabled: draftOf("answer-" + n.id).busy, text: "Close without an answer", onclick: () => closeAsk(s, n) }) : null)
      : big && big.split.mayAgree ? null : el("span", { class: "muted", text: big ? forJudge(big).length ? "Nobody has to answer this now. If no agent has judged it in a while, it waits for a person." : "The problem's owner can say yes to this, and so can those who may lock its tests." : n.agent ? "The problem's owner can answer it here, and so can the person whom the agent works for." : "Whoever works on the problem can answer it here." }));
}

// noteRow is one note of a conversation. What someone wrote to an agent (to) says
// whether it got there, on a desk that brings notes to agents.
function noteRow(s, n) {
  const got = !n.to ? "" : n.read ? ` · read ${ago(n.read)}` : (s.notes || []).some((x) => x.read) ? " · not read yet" : "";
  return el("div", { class: "note" },
    el("span", { class: "muted", text: `${begin(writer(n))}${n.question ? " asked" : ""}${n.task ? ` · ${taskTitle(s, n.task)}` : ""} · ${ago(n.at)}${got}` }),
    el("div", { class: "said", text: n.text }));
}

// talk is what an agent wrote and what was written to it, oldest first. Its
// open questions stand above, with their answer boxes.
function talk(s, a) {
  const id = agentId(a), notes = s.notes || [], by = (n) => (n.agent || n.holder) === (a.agent || a.holder);
  const its = new Set(notes.filter(by).map((n) => n.id));
  return notes.filter((n) => !(n.question && !n.answered)).filter((n) => by(n) || n.to === id || its.has(n.answers)).slice().sort((x, y) => new Date(x.at) - new Date(y.at));
}

// recent keeps a note in view for a day, and longer while its agent hasn't read it.
const recent = (n) => Date.now() - new Date(n.at) < 864e5 || !!n.to && !n.read;

function agentRow(s, a, tell) {
  const id = agentId(a), busy = !!a.doing, d = draftOf("to-" + id);
  const all = talk(s, a), open = allNotes.has(id), notes = open ? all : all.filter(recent).slice(-LAST_NOTES);
  return el("div", { class: "agentrow" },
    el("div", { class: "agenthead" }, el("span", { class: "dot " + (busy ? "s-verified on" : "s-waiting-for-lock"), "aria-hidden": "true" }),
      el("div", {}, el("b", { text: begin(who(a)) }), " ", whereItIs(s, a), " ",
        el("span", { class: "seat " + a.seat, text: seatName[a.seat] || a.seat }), el("span", { class: "muted", text: [a.model, agentClient(a.agent) ? "signed in as " + agentClient(a.agent) : ""].filter(Boolean).map((x) => " · " + x).join("") })),
      mayTell(a.holder) && a.seat !== "person" ? el("button", { class: "btn", type: "button", "data-keep": "write-" + id, "aria-expanded": d.open ? "true" : "false", text: d.open ? "Close" : "Write to it", onclick: () => { d.open = !d.open; render(); } }) : null),
    !a.doing && a.seat === "own" && a.holder === viewer() && tell ? el("div", { class: "muted" }, "To start it again, tell it:", tellLine(tell)) : null,
    all.length > notes.length || open ? el("div", {}, el("button", { type: "button", class: "link", text: open ? "Show the latest only" : all.length === 1 ? "Show the last message" : `Show all ${all.length} messages`,
      onclick: () => { if (open) allNotes.delete(id); else allNotes.add(id); render(); } })) : null,
    notes.map((n) => noteRow(s, n)),
    d.open ? sayBox(s, "to-" + id, `Write to ${who(a)}`, "Send", { to: id }) : null);
}

// boardNotes are the notes for everyone that no agent's row shows, such as a
// person's.
function boardNotes(s, list) {
  const shown = new Set(list.flatMap((a) => talk(s, a)).concat(openQuestions(s)).map((n) => n.id));
  return (s.notes || []).filter((n) => !shown.has(n.id)).slice().sort((x, y) => new Date(x.at) - new Date(y.at));
}

function boardBox(s, list) {
  const all = boardNotes(s, list), open = allNotes.has("board"), d = draftOf("board");
  if (!all.length && !canSay()) return null;
  return el("div", { class: "agentrow" },
    el("div", { class: "cardhead" }, el("b", { text: "Notes for everyone" }),
      canSay() ? el("button", { class: "btn", type: "button", "data-keep": "write-board", "aria-expanded": d.open ? "true" : "false", text: d.open ? "Close" : "Leave a note", onclick: () => { d.open = !d.open; render(); } }) : null),
    all.length > LAST_NOTES ? el("div", {}, el("button", { type: "button", class: "link", text: open ? "Show the latest only" : `Show all ${all.length} notes`,
      onclick: () => { if (open) allNotes.delete("board"); else allNotes.add("board"); render(); } })) : null,
    (open ? all : all.slice(-LAST_NOTES)).map((n) => noteRow(s, n)),
    d.open ? sayBox(s, "board", "A note for everyone who works on this", "Leave it", {}) : null);
}

// agentsBox is the whole strip: open questions first, then every agent. A
// desk that doesn't say where agents are shows none.
function agentsBox(s) {
  const list = agentsNow(s), asks = openQuestions(s);
  if (!list.length && !asks.length && !boardNotes(s, list).length) return null;
  const tell = s.tasks.flatMap((t) => t.attention || []).map((a) => a.tell).find(Boolean);
  return el("section", { class: "card agents" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Agents" }), el("span", { class: "muted", text: "where each one is, and what it asks" })),
      sessionStorage.getItem(TOKEN) && !config.project ? el("a", { href: "../devices/", text: "Your devices" }) : null),
    asks.map((n) => questionBox(s, n)), list.map((a) => agentRow(s, a, tell)), boardBox(s, list));
}

// asked says whether an attention is a question that the strip shows, with its
// answer box.
function asked(s, a) { return !!a.note && openQuestions(s).some((n) => n.id === a.note); }

// showAsked scrolls to the question in the page's address, once.
let shownAsked = false;
function showAsked() {
  const at = !shownAsked && location.hash.startsWith("#q-") && document.getElementById(location.hash.slice(1));
  if (!at) return;
  shownAsked = true;
  at.scrollIntoView({ block: "center" });
  const box = at.querySelector("textarea");
  if (box) box.focus({ preventScroll: true });
}
