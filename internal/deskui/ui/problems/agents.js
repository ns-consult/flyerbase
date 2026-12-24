// The agents strip on the problem page: where each agent is, what it asks,
// and a box to answer or write to it. The desk notes by itself what an agent
// does (agents); what agents and people write are its notes. An answer
// reaches the agent while it works or waits, so nobody has to carry messages.
// Uses ../shared/common.js, and status, problem and render from problem.js.
"use strict";

// What the reader is writing, by who or what it is for: {text, open, busy,
// error}. Kept here, since the live feed draws the page again at any time.
const drafts = new Map();
const allNotes = new Set(); // agents whose whole conversation is open
let feedAgents = null; // the live feed's agents, by id
const SILENT = 10 * 60000; // an agent that does something calls the desk far more often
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
  "found-none": "found nothing to do", said: "wrote a note",
};

// quiet says whether an agent that should be busy hasn't been heard of for so
// long that it has probably stopped.
function quiet(a) {
  return !!a.doing && ((a.until && Date.now() > new Date(a.until).getTime() + 60000) || (a.seen && Date.now() - new Date(a.seen) > SILENT));
}

// whereItIs puts in words what an agent does, or what it did last.
function whereItIs(s, a) {
  const on = a.task ? taskTitle(s, a.task) : "", since = a.since ? ` since ${clock(a.since)}` : "";
  const now = {
    working: `is working on ${on || "a task"}${since}`, attacking: `is attacking the tests of ${on || "a task"}${since}`,
    "waiting-for-task": `is waiting for a task${since}`, "waiting-for-tests": `is waiting for tests to attack${since}`,
  }[a.doing];
  if (now && quiet(a)) return `may have stopped: it last said that it ${now}${a.seen ? `, and was last seen at ${clock(a.seen)}` : ""}.`;
  if (now) return now + (a.until && a.doing.startsWith("waiting") ? `, until ${clock(a.until)}` : "") + ".";
  const l = a.last, did = l && didText[l.did];
  const after = did ? `, after it ${did}${l.task && l.did !== "found-none" && l.did !== "said" ? " " + taskTitle(s, l.task) : ""}` : "";
  return `isn't doing anything now. It was last seen at ${clock(a.seen || (l && l.at) || Date.now())}${after}.`;
}

// canSay says whether to offer writing: to a person who works on the problem.
function canSay() {
  const p = problems.find((x) => x.id === problem);
  return tools.has("desk_say") && !!p && !!p.works;
}

// sayBox is a text box and its button. key keeps what is typed, and args are
// what desk_say takes besides the text.
function sayBox(s, key, label, button, args) {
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
    el("div", { class: "chips" }, go, s.visibility === "public" ? el("span", { class: "muted", text: "Anyone can read what you write here." }) : null));
}

const openQuestions = (s) => (s.notes || []).filter((n) => n.question && !n.answered);
const writer = (n) => who({ holder: n.holder, agent: n.agent });

// questionBox is an agent's open question, with a box to answer it.
function questionBox(s, n) {
  return el("div", { class: "question", id: "q-" + n.id },
    el("div", {}, el("b", { text: `${begin(writer(n))} asks` }), el("span", { class: "muted", text: `${n.task ? " about " + taskTitle(s, n.task) : ""} · ${ago(n.at)}` })),
    el("div", { class: "said", text: n.text }),
    canSay() ? sayBox(s, "answer-" + n.id, "Your answer", "Send answer", { answers: n.id, ...(n.task ? { task: n.task } : {}) })
      : el("span", { class: "muted", text: "Someone who works on this problem can answer it here." }));
}

// noteRow is one note of a conversation. What someone wrote to an agent says
// whether it got there.
function noteRow(s, n, a) {
  const to = n.to || n.answers;
  const got = !to ? "" : n.read ? ` · read ${ago(n.read)}` : a.doing && !quiet(a) ? " · on its way" : " · it reads this when it next starts";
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

function agentRow(s, a, tell) {
  const id = agentId(a), busy = !!a.doing && !quiet(a), d = draftOf("to-" + id);
  const all = talk(s, a), open = allNotes.has(id), notes = open ? all : all.slice(-LAST_NOTES);
  return el("div", { class: "agentrow" },
    el("div", { class: "agenthead" }, el("span", { class: "dot " + (busy ? "s-verified on" : quiet(a) ? "s-leased" : "s-waiting-for-lock"), "aria-hidden": "true" }),
      el("div", {}, el("b", { text: begin(who(a)) }), " ", whereItIs(s, a), " ",
        el("span", { class: "seat " + a.seat, text: seatName[a.seat] || a.seat }), a.model ? el("span", { class: "muted", text: " " + a.model }) : null),
      canSay() && a.seat !== "person" ? el("button", { class: "btn", type: "button", "aria-expanded": d.open ? "true" : "false", text: d.open ? "Close" : "Write to it", onclick: () => { d.open = !d.open; render(); } }) : null),
    !a.doing && a.seat === "own" && a.holder === viewer() && tell ? el("div", { class: "muted" }, "To start it again, tell it:", tellLine(tell)) : null,
    all.length > notes.length || open && all.length > LAST_NOTES ? el("div", {}, el("button", { type: "button", class: "link", text: open ? "Show the latest only" : `Show all ${all.length} messages`,
      onclick: () => { if (open) allNotes.delete(id); else allNotes.add(id); render(); } })) : null,
    notes.map((n) => noteRow(s, n, a)),
    d.open ? sayBox(s, "to-" + id, `Write to ${who(a)}`, "Send", { to: id }) : null);
}

// agentsBox is the whole strip: open questions first, then every agent. A
// desk that doesn't say where agents are shows none.
function agentsBox(s) {
  const list = agentsNow(s), asks = openQuestions(s);
  if (!list.length && !asks.length) return null;
  const tell = s.tasks.flatMap((t) => t.attention || []).map((a) => a.tell).find(Boolean);
  return el("section", { class: "card agents" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Agents" }), el("span", { class: "muted", text: "where each one is, and what it asks" }))),
    asks.map((n) => questionBox(s, n)), list.map((a) => agentRow(s, a, tell)));
}

// asked says whether an attention is a question that the strip shows.
function asked(s, a) { return a.reason === "question" && openQuestions(s).some((n) => n.id === a.note); }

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
