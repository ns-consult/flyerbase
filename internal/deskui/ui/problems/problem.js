// The problem page: a shared problem's live map. It draws every task by
// area, coloured by where it is, with who holds it, each attempt and what
// needs a person. The live feed (../shared/live.js) says when a task moves; desk_status
// has the rest, read after each move, or every few seconds without a feed.
"use strict";

let problems = [], problem = "", status = null, picked = "";
// The last state each task was drawn in, so a change can pop.
const seen = new Map();
// The live feed: whether it is connected, how to stop it, which problem it
// follows, its last word on each task, and the moves to tell of.
let live = false, stopFeed = null, following = "", feed = null, moves = [];
let feedChecks = {}; // what the checker is on, by the feed: {checks, checking}
let feedRest = ""; // the feed's last word on everything else
// Moves just heard of: desk_status may still trail the feed by a moment.
const heard = new Map();
const TRAIL = 8000, SHOWN = 6;
// The hand-in the reader is turning down, {handin, reason, busy, error}, and
// what came of the last one.
let refusing = null, refused = null;
// The cards of known gaps, by card id, once someone asked to see their fixes.
const cards = new Map();

// The states, in the feed's order of precedence, with what people call them.
const states = [
  ["merged", "Merged"], ["verified", "Verified"], ["checking", "Being checked"], ["leased", "Being worked"],
  ["in-parts", "Made in parts"], ["open", "Open"], ["waiting-for-lock", "Waiting for a lock"], ["closed", "Off the board"],
];
const stateName = Object.fromEntries(states);
const reasonText = {
  "no-spec": "It waits for an agent to write its tests", "attack-waiting": "Tests wait for an attack", "lock-waiting": "Tests wait for a lock",
  "spec-seems-wrong": "The spec seems wrong", "too-big": "Too big for one task", "needs-other-task": "Needs another task first",
  "over-attempts": "Out of tries", "merge-waiting": "Waits for its merge", "look-waiting": "A member's change waits for the owner's look", "fault-waiting": "Held: an agent proved that it lets something through",
  "budget-low": "The token budget runs low", "budget-spent": "The token budget is spent",
  question: "An agent asks", unclear: "It isn't clear what is meant",
  "release-waiting": "Finished work waits for a release", "branch-late": "The branch for finished work isn't keeping up",
};

// The checks a hand-in goes through, by the checker's names for them.
const checkText = {
  apply: "applying to main", scope: "the paths it may change", dependencies: "the dependencies it may add",
  "must-pass": "the tests it has to pass", "keep-passing": "the tests that have to keep passing",
  rerun: "the second run, where every test is made to fail", holdout: "the hidden tests",
};

page.signedIn = () => "Signed in.";

// An entry in a task's attention is an agent's turn while one may still come
// and write its tests, or judge the parts that another one would make of it, as the
// desk says. Tests that nobody has written, or tried to cheat, stay an agent's once none
// has come for a while (writeBox): a person at most starts one. Every other entry is a person's.
const agentsTurn = (a) => a.turn === "writer" || a.turn === "judge" || a.reason === "no-spec" || a.reason === "attack-waiting";
function forPerson(t) { return (t.attention || []).filter((a) => !agentsTurn(a)); }
function forJudge(t) { return (t.attention || []).filter((a) => a.turn === "judge"); }
function forWriter(t) { return (t.attention || []).filter((a) => a.turn === "writer" || a.reason === "no-spec"); }
function notWritten(t) { return stateOf(t) === "to-write" && forWriter(t).some((a) => !a.turn); }
// cardOf is what the lock queue has on a task's newest tests, or nothing if nobody has
// written any. A task's own spec is the locked one, so it doesn't tell.
const cardOf = (t) => (status && status.cards || []).find((c) => c.task === t.task);
const sentForStronger = (c) => c.state === "blocked" || c.rules === "rewrite";
// hasTests says that a task has tests that nobody has locked yet. Where the queue can't be
// read, what the task still needs tells.
function hasTests(t) {
  if (t.state !== "waiting-for-lock" || t.writing || waitsForPart(t)) return false;
  const c = cardOf(t);
  if (status && status.cards) return !!c && !sentForStronger(c);
  return (t.attention || []).every((a) => a.reason === "attack-waiting" || a.reason === "lock-waiting");
}
// inLine says that a task's tests were attacked, or nobody attacks them any more, or its
// work was handed in, and the checker hasn't come to it yet.
function inLine(s, t) {
  if (checkOf(s, t.task)) return false;
  const c = hasTests(t) && cardOf(t);
  return t.state === "checking" || !!c && c.state === "unchecked" && (c.attacks > 0 || c.closes) && !agentsNow(s).some((a) => a.doing === "attacking" && a.task === t.task);
}
// needsStronger says that a task has tests, and what checked them sent them back to an
// agent: wrong fixes get past them, or the rules can't lock them.
function needsStronger(t) {
  const c = cardOf(t);
  if (status && status.cards) return t.state === "waiting-for-lock" && !t.writing && !!c && sentForStronger(c);
  return stateOf(t) === "to-write" && !t.spec && forWriter(t).some((a) => a.reason === "no-spec" && !/^Nobody has drafted/.test(a.detail || ""));
}
// toMerge says that a task's work passed and only its merge is left: good news
// that waits for a person, not something that went wrong.
function toMerge(t) { const l = forPerson(t); return t.state === "verified" && l.length > 0 && l.every((a) => a.reason === "merge-waiting"); }
// toLook says that a member's work passed, and stays off the problem's branch until its
// owner has looked at it.
function toLook(t) { const l = forPerson(t); return t.state === "verified" && l.length > 0 && l.every((a) => a.reason === "look-waiting"); }
const lookHref = (s, t) => "../release/?problem=" + encodeURIComponent(s.problem) + "#look-" + encodeURIComponent(t.task);
function stateOf(t) { return toMerge(t) ? "to-merge" : toLook(t) ? "to-look" : forPerson(t).length ? "attention" : t.writing ? "writing" : forWriter(t).length ? "to-write" : forJudge(t).length ? "to-judge" : waitsForPart(t) ? "waits-for-part" : waitsToGoOut(t) ? "on-branch" : t.released ? "released" : t.state; }
// waitsToGoOut says that a task's work is on the problem's branch for finished
// work, and no release has taken it to the main one yet.
function waitsToGoOut(t) { return t.state === "merged" && !!(status && status.branch) && !t.released && (!inParts(t) || partsOf(status, t).some(waitsToGoOut)); }
const drawnName = { ...stateName, attention: "Needs a person", writing: "Tests being written", "to-write": "Waits for its tests", "waits-for-part": "Waits for another part", "to-judge": "Its parts wait for a second agent", "to-merge": "Passed, waits for its merge", "to-look": "Passed, waits for the owner's look", "on-branch": "Waits for a release", released: "Released" };
// who names a holder. A house agent holds a task itself, as agent:{name}.
function who(h) {
  if (!h.agent) return h.holder.startsWith("agent:") ? h.holder.slice(6) : personName(h.holder);
  if (h.holder.startsWith("agent:") || h.agent.startsWith("client:")) return agentName(h.agent, shared(h.agent));
  return `${h.agent} for ${personName(h.holder)}`;
}

// shared says whether another agent here goes by the same name as agent id, so that
// the name alone doesn't tell whose it is.
function shared(id) {
  const name = (agentParts(id) || {}).name;
  const other = (h) => h && h.agent && h.agent !== id && !!name && (agentParts(h.agent) || {}).name === name;
  return (status ? status.tasks : []).some((t) => [t.holder, ...(t.attempts || []).flatMap((a) => [a, ...(a.readings || []).flatMap((r) => [r, r.test && r.test.opinion])])].some(other))
    || (status ? [...(status.agents || []), ...(status.notes || [])] : []).some(other);
}

// A try's end in words. One that was handed in is judged by its verdict,
// which only its author sees when it failed.
const outcomes = { "gave-up": "given back", expired: "ran out of time", revoked: "taken back" };
function howEnded(a) {
  if (a.rejected) return a.rejected.broke ? ["broke something", "expired"] : a.rejected.conflictsWith ? ["stopped merging", "expired"] : a.rejected.commit ? ["reverted", "rejected"] : a.rejected.takenBack ? ["taken back", "rejected"] : ["turned down", "rejected"];
  if (a.verified) return [status && status.untested ? "done" : "verified", "verified"];
  if (a.outcome === "done") return a.verdict === "fail" ? ["failed its check", "failed"] : ["handed in", "handed-in"];
  return [silent(a) ? "went quiet" : outcomes[a.outcome] || a.outcome, a.outcome];
}

// silent says that a try ended since the desk no longer heard from its agent,
// not because the time for the task was up.
const silent = (a) => a.outcome === "expired" && /^no heartbeat/.test(a.note || "");

// stopped says that a program gave the task back for an agent that it stopped or that
// couldn't work. That says nothing about the task, so it is no try at it.
const stopped = (a) => a.why === "stopped";
// numbered gives each try its number, and none to those that were stopped.
function numbered(list) { let n = 0; return list.map((a) => [a, stopped(a) ? 0 : ++n]); }

// idleBox says when tasks could be taken and nobody is on any, which a board
// full of open tiles doesn't tell by itself. A spent budget has its own line.
function idleBox(s) {
  const c = s.counts || {};
  if (!c.open || c.leased || c.checking || budgetSpent(s)) return null;
  if (agentsNow(s).some((a) => a.doing === "working" || a.doing === "waiting-for-task" || a.doing === "waiting-for-work")) return null;
  const free = s.tasks.filter((t) => t.state === "open" && !forPerson(t).length && !forWriter(t).length);
  if (!free.length) return null;
  // Whoever went quiet last may only need its connection back.
  const last = free.flatMap((t) => (t.attempts || []).slice(-1).filter(silent).map((a) => ({ ...a, title: t.title || t.task })))
    .sort((x, y) => new Date(y.ended) - new Date(x.ended))[0];
  const p = problems.find((x) => x.id === problem);
  return el("div", { class: "banner info idle" },
    el("b", { text: `Nobody is working on this right now. ${free.length === 1 ? "One task is" : free.length + " tasks are"} free to take.` }),
    last ? el("div", { text: `${begin(who(last))} was on "${last.title}" until the desk stopped hearing from it, ${ago(last.ended)}. It may have lost its connection.` }) : null,
    p && p.works ? el("div", {}, el("a", { href: joinHref(), text: "How to start one of your agents" })) : null);
}

// workBox says who is at work right now, so that a page whose other tasks wait doesn't
// read as if nothing goes on.
function workBox(s) {
  const on = helpersOf(s).shown.filter((h) => h.on.length);
  const checks = checkerOn(s).filter((c) => s.tasks.some((t) => t.task === c.task)), line = s.tasks.filter((t) => inLine(s, t)).length;
  if (!on.length && !checks.length) return null;
  const say = { work: "works on", write: "writes the tests of", attack: "tries to cheat the tests of", read: "reviews" };
  return el("div", { class: "banner ok atwork" }, el("b", {}, el("span", { class: "livedot", "aria-hidden": "true" }), !on.length ? "The checker is at work" : on.length === 1 ? "One agent is at work" : `${on.length} agents are at work`),
    on.map((h) => el("div", {}, `${begin(who(h.a))} `, h.on.map((x, i) => [i ? ", and " : "", say[x.kind] + " ", el("b", { text: nameOf(s, x.task) })]).flat(), ".")),
    checks.length ? el("div", {}, "The checker ", checks.flatMap((c, i) => [i ? i === checks.length - 1 ? ", and " : ", " : "", c.for === "card" ? "runs the tests of " : "checks ", el("b", { text: nameOf(s, c.task) }), c.steps ? `, step ${c.step} of ${c.steps}` : ""]), line ? `. ${line} more ${line === 1 ? "waits" : "wait"} for it.` : ".") : null);
}

// writeBox says that tasks wait for an agent to write or attack their tests and none has
// come for a while: nobody has to decide anything, but someone may want to start an agent.
function writeBox(s) {
  const bare = s.tasks.filter(notWritten), calm = s.tasks.filter((t) => !forPerson(t).length && (t.attention || []).some((a) => a.reason === "attack-waiting"));
  if (!bare.length && !calm.length || budgetSpent(s)) return null;
  const line = (l, what) => l.length ? el("b", { text: `${l.length === 1 ? "One task waits" : l.length + " tasks wait"} for an agent to ${what} ${l.length === 1 ? "its" : "their"} tests.` }) : null;
  const tell = [...new Set([...bare, ...calm].flatMap((t) => t.attention).filter(agentsTurn).map((a) => a.tell).filter(Boolean))];
  return el("div", { class: "banner info idle" }, el("div", {}, line(bare, "write"), " ", line(calm, "try to cheat")),
    el("div", { text: `No agent is on ${bare.length + calm.length === 1 ? "it" : "them"} yet, and there is nothing to decide here.` }),
    tell.length ? el("details", { "data-keep": "start-one", open: startOpen, ontoggle: (e) => { startOpen = e.target.open; } }, el("summary", { text: "Start one of your agents on it" }), tell.map(tellLine)) : null);
}
let startOpen = false;

function summary(s) {
  const c = s.counts || {}, real = realTasks(s), off = real.filter((t) => t.state === "closed").length, total = real.length - off;
  const done = real.filter(isDone).length;
  const parts = [`${done} of ${total} done${s.untested ? "" : " or verified"}.`];
  if (c.leased) parts.push(`${c.leased} being worked.`);
  if (c.checking) parts.push(`${c.checking} being checked.`);
  if (c.open) parts.push(`${c.open} open.`);
  const out = real.filter(waitsToGoOut).length;
  if (out) parts.push(`${out} on ${s.branch}, waiting for a release.`);
  const later = real.filter(waitsForPart).length, locks = real.filter((t) => hasTests(t)).length;
  if (locks > 0) parts.push(s.lockAfterAttacks ? `${locks} ${locks === 1 ? "has its" : "have their"} tests attacked and checked.` : `${locks} waiting for their tests to be locked.`);
  if (budgetSpent(s)) parts.push(spentLine(s));
  const draft = s.tasks.filter((t) => stateOf(t) === "to-write").length, need = s.tasks.filter((t) => stateOf(t) === "attention").length;
  if (off) parts.push(`${off} taken off the board.`);
  const merge = s.tasks.filter(toMerge).length;
  if (merge) parts.push(`${merge} passed and wait${merge === 1 ? "s" : ""} for a person to merge ${merge === 1 ? "it" : "them"}.`);
  const look = s.tasks.filter(toLook).length;
  if (look) parts.push(`${look} passed and wait${look === 1 ? "s" : ""} for the owner's look before ${look === 1 ? "it goes" : "they go"} on ${s.branch || "the branch for finished work"}.`);
  const writing = s.tasks.filter((t) => stateOf(t) === "writing").length;
  if (writing) parts.push(`${writing} ${writing === 1 ? "has its" : "have their"} tests written now.`);
  if (later) parts.push(`${later} wait${later === 1 ? "s" : ""} for another part to be done first.`);
  const judged = real.filter((t) => stateOf(t) === "to-judge").length;
  if (judged) parts.push(`${judged === 1 ? "One is" : judged + " are"} too big for one change, and a second agent looks at the parts first.`);
  if (draft) parts.push(`${draft} wait${draft === 1 ? "s" : ""} for an agent to write ${draft === 1 ? "its" : "their"} tests.`);
  if (need) parts.push(`${need} need${need === 1 ? "s" : ""} a person.`);
  return parts.join(" ");
}

// said is where one of the problem's house agents says it stands, in the
// agent's own words, so it is set as text and always names who wrote it.
function said(s) {
  const m = s.summary;
  if (!m || !m.text) return null;
  return el("section", { class: "card said" }, el("h2", { text: "Where it stands" }),
    el("p", { class: "words", text: m.text }),
    el("span", { class: "muted", text: ["Written by " + (agentName(m.agent) || "a house agent"), m.model, m.at ? ago(m.at) : ""].filter(Boolean).join(" · ") }));
}

// untoldText says how much of the agents' work ended without a word on what
// it took, so that a count without it isn't read as all there was.
function untoldText(n) { return n ? `${n} piece${n === 1 ? "" : "s"} of work didn't say what ${n === 1 ? "it" : "they"} took` : ""; }

// spentText is what x has spent: at least that much if some of it wasn't
// counted, and "None counted" rather than 0 if none of it was.
function spentText(x) { return !x.untold ? tok(x.tokens) : x.tokens ? "At least " + tok(x.tokens) : "None counted"; }

// when is a finish time as a day, with the hour when it's within a day.
function when(t) {
  const d = new Date(t), hrs = (d - Date.now()) / 3.6e6;
  if (hrs < 1) return "within the hour";
  if (hrs < 24) return "in " + Math.round(hrs) + "h";
  return d.toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric" });
}

function range(lo, hi, f) { return f(lo) === f(hi) ? f(lo) : `${f(lo)} to ${f(hi)}`; }

// outlook is the forecast strip: tokens spent, tasks left, and when the
// rest might be done and what it might cost, once 3 tasks are done.
function outlook(s) {
  const f = s.forecast || {};
  const stat = (label, value, sub) => el("div", { class: "stat" }, el("span", { class: "muted", text: label }), el("b", { text: value }), sub ? el("span", { class: "muted", text: sub }) : null);
  const left = f.left != null ? f.left : realTasks(s).filter((t) => !isDone(t)).length;
  const kids = [stat("Tokens spent", s.budget && !renews(s) && !ownersOnly(s) && (s.tokens || !s.untold) ? `${spentText(s)} of ${tok(s.budget)}` : spentText(s),
    untoldText(s.untold) || (s.budget && ownersOnly(s) ? "by everybody, members too" : renews(s) ? "in all" : s.budget ? `${Math.round((100 * (s.tokens || 0)) / s.budget)}% of the budget` : "by all the work so far")), stat("Tasks left", String(left), `${f.done || 0} done`)];
  if (left === 0) kids.push(stat("Forecast", "Done", s.untested ? "every item is done" : "every task is verified or merged"));
  else if (f.need >= left) kids.push(stat("Forecast", "Too few tasks", "it needs some done and more still to do"));
  else if (f.need) kids.push(stat("Forecast", "Not yet", `after ${f.need} more task${f.need === 1 ? " is" : "s are"} done`));
  else {
    kids.push(f.finishLow ? stat("Likely done", range(f.finishLow, f.finishHigh, when), "from how fast tasks finish") : stat("Likely done", "Not yet", "needs 3 finish times"));
    kids.push(f.tokensLow ? stat("Tokens to finish", range(f.tokensLow, f.tokensHigh, tok), fits(s) || "from what done tasks took") : stat("Tokens to finish", "Not yet", "needs 3 token counts"));
  }
  return el("div", { class: "outlookwrap" }, el("section", { class: "outlook", "aria-label": "Forecast" }, kids), budgetBar(s));
}

function bar(s) {
  const all = realTasks(s), total = Math.max(1, all.length);
  const segs = [...states.map(([k]) => k), "to-merge", "to-look", "on-branch", "released", "waits-for-part", "to-judge", "to-write", "writing", "attention"].map((k) => [k, all.filter((t) => stateOf(t) === k).length]);
  return el("div", {},
    el("div", { class: "bar", role: "img", "aria-label": summary(s) }, segs.filter(([, n]) => n > 0).map(([k, n]) => {
      const x = el("span", { class: "s-" + k }); x.style.width = (100 * n) / total + "%"; return x;
    })),
    // The graph says it in words at each item.
    view === "graph" ? null : el("div", { class: "legend" }, segs.filter(([, n]) => n > 0).map(([k, n]) =>
      el("span", {}, el("span", { class: "dot s-" + k }), `${drawnName[k]} ${n}`))));
}

// calmNeed: the work passed, and only a person's yes is left.
// byOwner says that the owner decides about the change on the release page.
const byOwner = (a) => a.reason === "look-waiting" || a.reason === "fault-waiting";
const calmNeed = (a) => a.reason === "merge-waiting" || a.reason === "look-waiting";

function needsBox(s) {
  // Tasks that need the same thing from a person share a row.
  const rows = new Map();
  for (const t of s.tasks) for (const a of forPerson(t).filter((x) => !asked(s, x))) {
    const key = a.reason + "\n" + (a.fix || "");
    rows.set(key, [...(rows.get(key) || []), { t, a }]);
  }
  const list = [...rows.values()];
  const open = (t) => { picked = t.task; render(); };
  const whole = (s.attention || []).filter((a) => !asked(s, a)).map((a) => el("div", { class: "need whole" },
    el("span", { class: "glyph", "aria-hidden": "true", text: a.reason.startsWith("budget") ? "$" : "!" }),
    el("div", {}, el("b", { text: `The whole problem: ${reasonText[a.reason] || a.reason}` }), el("div", { text: a.detail }),
      a.fix ? el("div", { class: "muted" }, el("b", { text: "Fix: " }), a.fix) : null),
    a.reason === "release-waiting" && tools.has("desk_changes") ? el("a", { class: "btn", href: "../release/?problem=" + encodeURIComponent(s.problem), text: "See the changes" }) : el("span", {})));
  if (!list.length && !whole.length) return null;
  return el("section", { class: "card" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Needs a person" }), el("span", { class: "muted", text: "the agents carry on with everything else" }))),
    whole,
    list.map((row) => ({ row, t: row[0].t, a: row[0].a })).map(({ row, t, a }) => el("div", { class: "need" + (calmNeed(a) ? " good" : "") },
      el("span", { class: "glyph", "aria-hidden": "true", text: calmNeed(a) ? "✓" : "!" }),
      el("div", {}, el("b", { text: `${row.length > 1 ? row.length + " tasks" : t.title || t.task}: ${reasonText[a.reason] || a.reason}` }),
        row.length > 1 ? el("ul", {}, row.map((r) => el("li", {}, el("button", { type: "button", class: "link", text: r.t.title || r.t.task, onclick: () => open(r.t) }))))
          : el("div", { text: named(withoutIds(a.detail)) }),
        byOwner(a) ? null : a.pull ? el("div", { class: "muted" }, el("b", { text: "Fix: " }), changeId(a.pull) ? "Read the change in its panel" : ["Review and merge ", safeLink(a.pull, pullName(a.pull))], startWith(a)) : a.fix ? el("div", { class: "muted" }, el("b", { text: "Fix: " }), fixText(a)) : null),
      byOwner(a) && row.length === 1 && tools.has("desk_changes") ? el("a", { class: "btn", href: lookHref(s, t), text: "Look at it" })
        : a.reason === "lock-waiting" ? el("a", { class: "btn", href: "../locks/?problem=" + encodeURIComponent(s.problem), text: "Lock tests" })
        : row.length > 1 ? el("span", {}) : el("button", { class: "btn", type: "button", text: "Open", onclick: () => open(t) }))));
}

const seatWork = { attacking: "attacks its tests", reading: "reads its change", judging: "judges an objection to it", "judging-split": "looks at its parts" };
// nowText says in a few words what happens to a task now, or what it waits for.
function nowText(s, t) {
  // Whoever attacks, reads or judges holds no lease, so only the agents tell.
  const st = stateOf(t), on = agentsNow(s).find((a) => a.task === t.task && seatWork[a.doing]);
  const c = checkOf(s, t.task);
  return c ? (c.for === "card" ? "its tests are being checked" : "being checked") + (c.steps ? `, run ${c.step} of ${c.steps}` : " now")
    : on && !t.holder && !t.writing ? `${who(on)} ${seatWork[on.doing]}`
    : inParts(t) && st === "in-parts" ? partsDone(s, t) : judgeOf(s, t) && st === "to-judge" ? `${who(judgeOf(s, t))} looks at its parts` : t.holder ? `${who(t.holder)} works on it` : t.writing && st === "writing" ? `${who(t.writing)} writes its tests`
    : inLine(s, t) ? "waits for the checker" : needsStronger(t) ? "waits for stronger tests" : st === "waiting-for-lock" && s.lockAfterAttacks ? "waits for attacks on its tests" : (drawnName[st] || st).toLowerCase();
}

// pickTask opens a task's panel, or closes it. On a narrow screen the panel is
// below everything else that shows the tasks, so the page goes there.
function pickTask(id) {
  picked = picked === id ? "" : id;
  render();
  const p = picked && document.querySelector(".panel");
  if (p && p.getBoundingClientRect().top > innerHeight - 160) p.scrollIntoView({ block: "start", behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth" });
}

function mapBox(s) {
  const groups = view === "epics" && hasEpics(s) ? epicGroups(s) : areaGroups(s);
  const fresh = new Set();
  for (const t of s.tasks) {
    const st = stateOf(t);
    if (seen.has(t.task) && seen.get(t.task) !== st) fresh.add(t.task);
    seen.set(t.task, st);
  }
  const on = s.tasks.find((t) => t.task === picked);
  return el("section", { class: "areas", "aria-label": view === "epics" && hasEpics(s) ? "Tasks by epic" : "Tasks by area" }, groups.map(({ head, tasks: ts }) => el("div", { class: "area" }, head,
    el("div", { class: "tiles" }, ts.map((t) => {
      const st = stateOf(t);
      return el("button", { type: "button", class: `tile s-${st}${fresh.has(t.task) ? " pop" : ""}${picked === t.task ? " on" : on && isKin(on, t) ? " kin" : ""}`,
        "data-task": t.task, "aria-pressed": picked === t.task ? "true" : "false", onclick: () => pickTask(t.task) },
        el("span", { text: t.title || t.task }),
        gapMatters(t) ? el("span", { class: "gapmark", text: "known gap" }) : null,
        el("span", { class: "who2", text: nowText(s, t) }));
    })))));
}

// reopened says why a task that had passed is open again. The move doesn't
// tell a no from a newer spec's lock; the task's attempts do, once read.
function reopened(m, title, t, by) {
  const no = (t.attempts || []).map((a) => a.rejected).find((r) => r && new Date(r.at).getTime() === new Date(m.at).getTime());
  if (no && no.broke) return `The work on ${title} broke something on the branch, so it is open again`;
  if (no && no.conflictsWith) return `The change for ${title} no longer merges, so it is open again`;
  if (no && no.commit) return `The work on ${title} was reverted, so it is open again`;
  if (no && no.takenBack) return `${by} took back the change for ${title}, so it is open again`;
  if (no && no.opinion) return `Two agents turned down the hand-in for ${title}, so it is open again`;
  if (m.by.holder === "checker") return `The work on ${title} no longer counts, so it is open again`;
  return no ? `${by} turned down the hand-in for ${title}, so it is open again` : `${by} put ${title} back on the board`;
}

// moveText says a move of task t in a sentence.
function moveText(m, t) {
  const title = t.title || t.task;
  const by = m.by && (m.by.holder === "checker" ? "The checker" : m.by.holder === "rules" ? "The problem's rules" : begin(who(m.by)));
  switch (m.state) {
    case "leased": return by ? `${by} took ${title}` : `${title} is being worked`;
    case "checking": return by ? `${by} handed in ${title}` : `${title} is being checked`;
    case "verified": return `${by || "The checker"} verified ${title}`;
    case "in-parts": return by ? `${by} said yes to making ${title} in parts` : `${title} is made in parts`;
    case "merged": if (inParts(t)) return `All parts of ${title} are done`;
      return m.released ? `${title} went out in a release` : status && status.branch ? `${title} is on ${status.branch}, and waits for a release` : `${title} was merged`;
    // A newer version of its tests moves it within the same state.
    case "waiting-for-lock": if (t.partOf && !t.spec && !m.from) return `${title} is on the board, as a part of ${taskTitle(status, t.partOf)}`;
      return m.again ? `${title} has a new version of its tests` : `The tests for ${title} wait for a lock`;
    case "closed": return by ? `${by} took ${title} off the board` : `${title} was taken off the board`;
    case "open": if ((m.from === "verified" || m.from === "merged") && by) return reopened(m, title, t, by);
      if (m.from === "waiting-for-lock" && m.by && m.by.holder === "rules") return `${by} locked the tests for ${title}, so agents can take it`;
      return m.from === "waiting-for-lock" ? `The tests for ${title} are locked, so agents can take it` : `${title} is open again`;
    default: return `${title}: ${stateName[m.state] || m.state}`;
  }
}

// movesBox tells the latest moves, newest first.
function movesBox(s) {
  const tasks = new Map(s.tasks.map((t) => [t.task, t]));
  const list = moves.filter((m) => tasks.has(m.task)).slice(0, SHOWN);
  const on = checkerOn(s).filter((c) => tasks.has(c.task));
  if (live === null || (!live && !list.length && !on.length)) return null;
  return el("section", { class: "card moves" },
    el("div", { class: "cardhead" }, el("h2", { text: "Just happened" }),
      el("span", { class: "chip" + (live ? " ok" : "") }, live ? el("span", { class: "livedot", "aria-hidden": "true" }) : null, live ? "Live" : "Reconnecting…")),
    on.map((c) => checkerLine(c, tasks.get(c.task).title || c.task)),
    list.length ? el("ol", { "aria-live": "polite" }, list.map((m) => {
      const li = el("li", { class: m.fresh ? "in" : "", "data-move": m.task },
        el("span", { class: "dot s-" + m.state, "aria-hidden": "true" }),
        el("button", { type: "button", class: "link", text: moveText(m, tasks.get(m.task)), onclick: () => { picked = m.task; render(); } }),
        el("span", { class: "muted", text: ago(m.at) }));
      return li;
    })) : el("p", { class: "muted", text: "Nothing has moved yet. Each move shows here as it happens." }));
}

// checkerCard says what the checker is on where there is no live feed.
function checkerCard(s) {
  const on = checkerOn(s).filter((c) => s.tasks.some((t) => t.task === c.task));
  return on.length ? el("section", { class: "card" }, on.map((c) => checkerLine(c, nameOf(s, c.task)))) : null;
}

// fly sends a dot from a move's line to its task on the map.
function fly(task) {
  if (matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  const from = document.querySelector(`[data-move="${CSS.escape(task)}"] .dot`), to = document.querySelector(`[data-task="${CSS.escape(task)}"]`);
  if (!from || !to) return;
  const a = from.getBoundingClientRect(), b = to.getBoundingClientRect();
  const x = b.left + b.width / 2 - a.left, y = b.top + b.height / 2 - a.top;
  const dot = el("span", { class: from.className + " flying", "aria-hidden": "true" });
  dot.style.left = a.left + "px"; dot.style.top = a.top + "px";
  document.body.append(dot);
  dot.animate([
    { transform: "translate(0, 0) scale(1)" },
    { transform: `translate(${x * 0.5}px, ${y * 0.5 - 60}px) scale(1.8)`, offset: 0.5 },
    { transform: `translate(${x}px, ${y}px) scale(1)`, opacity: 0.4 },
  ], { duration: 900, easing: "ease-in-out" }).finished.catch(() => {}).then(() => dot.remove());
}

// overlay puts what the feed just said over a status that may trail it, and
// says in trails whether it did.
let trails = false;
function overlay() {
  trails = false;
  if (!status) return;
  for (const t of status.tasks) {
    const h = heard.get(t.task);
    if (!h) continue;
    if (Date.now() - h.when > TRAIL) { heard.delete(t.task); continue; }
    if (t.state === h.state) continue;
    trails = true;
    t.state = h.state;
    t.holder = h.state === "leased" && h.by ? { holder: h.by.holder, agent: h.by.agent, seat: h.by.seat, since: h.at } : undefined;
  }
  if (!trails) return;
  status.counts = {};
  for (const t of status.tasks) status.counts[t.state] = (status.counts[t.state] || 0) + 1;
}

// onFeed takes the whole feed, finds what moved since the last one, shows
// it at once and then reads the rest from desk_status.
function onFeed(f) {
  const was = feed, tasks = f.tasks || {}, fresh = [];
  const { checks, checking, ...rest } = f, all = JSON.stringify(rest), same = all === feedRest;
  feed = tasks; feedChecks = { checks, checking }; feedAgents = f.agents || null; feedRest = all;
  if (status) Object.assign(status, feedChecks);
  // Only the checker got further: desk_status has no more to tell.
  if (was && same) { render(); return; }
  const known = new Set(status ? status.tasks.map((t) => t.task) : []);
  for (const [task, t] of Object.entries(tasks)) {
    const old = was ? was[task] : null;
    // The first feed tells of the moves before this page opened.
    if (!was) { if (t.from && t.at) moves.push({ task, ...t }); continue; }
    if (old && old.state === t.state && old.at === t.at) continue;
    if (old || known.has(task)) fresh.push({ task, ...t, at: t.at || new Date().toISOString(), fresh: true, again: !!old && old.state === t.state });
    heard.set(task, { ...t, when: Date.now() });
  }
  moves = [...fresh, ...moves].sort((a, b) => new Date(b.at) - new Date(a.at)).slice(0, 30);
  overlay(); render();
  for (const m of moves) m.fresh = false;
  fresh.forEach((m) => fly(m.task));
  if (was) reload();
}

// reload reads desk_status again; moves that come while it reads ask for
// one more read, not one each.
let reading = false, again = false, lastRead = 0;
async function reload() {
  if (reading) { again = true; return; }
  reading = true;
  do {
    if (again) await wait(700);
    again = false; await load(); render();
  } while (again);
  reading = false;
  // Some tasks still trail what the feed said: look once more.
  if (trails) setTimeout(() => { if (trails && !reading) reload(); }, TRAIL / 2);
}

// followFeed follows the problem's live feed, where the desk has one.
function followFeed() {
  const want = status && status.live && document.visibilityState === "visible" ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want; live = false; feed = null; feedAgents = null; moves = []; heard.clear();
  if (want) stopFeed = follow(status.live, onFeed, (on) => { if (on !== live) { live = on; render(); } });
}

// gapMatters says whether a task's known gap still needs watching: once it
// is merged or closed, no review is left to catch anything.
function gapMatters(t) { return !!t.gap && (t.state !== "merged" || waitsToGoOut(t)) && t.state !== "closed"; }

// gapNote tells of the wrong fixes a locker accepted: they pass the task's
// tests, so only whoever reviews the pull request can stop one.
function gapNote(t) {
  const g = t.gap;
  if (!g) return null;
  const fakes = once(g.fakes || [], (f) => f.patch), n = fakes.length, v = cards.get(g.card);
  const names = fakes.map((f) => f.name).filter(Boolean).join(", ");
  const shown = v && v.fakePatches ? once(v.fakePatches, (p) => p.sha256).filter((p) => fakes.some((f) => f.patch === p.sha256)) : [];
  return el("div", { class: "banner info gapnote" },
    el("div", {}, el("b", { text: "Known gap. " }), `${n === 1 ? "A wrong fix passes" : n + " wrong fixes pass"} its tests${names ? ` (${names})` : ""}. ${g.by ? `${begin(personName(g.by))} accepted that when locking it: "${g.why}"` : `The problem's rules locked the tests all the same, after ${rounds(t.lockedAfterAttacks)}.`}`),
    gapMatters(t) ? el("div", { text: `Before ${waitsToGoOut(t) ? "a release takes it" : "it merges"}, check that it isn't a fix like ${n === 1 ? "that one" : "those"}.` }) : null,
    v ? null : el("div", {}, el("button", { class: "btn", type: "button", text: n === 1 ? "Show the wrong fix" : "Show the wrong fixes", onclick: async () => {
      cards.set(g.card, { loading: true }); render();
      try { cards.set(g.card, await call("desk_card", { card: g.card })); } catch (e) { cards.set(g.card, { error: e.message }); }
      render();
    } })),
    v && v.loading ? el("span", { class: "muted", text: "Reading the card…" }) : null,
    v && !v.loading && !shown.length ? el("span", { class: "muted", text: v.error || "The desk doesn't show them to you." }) : null,
    shown.map((p) => el("div", {}, el("b", { text: p.name }), diffBox(p.patch))));
}

// canRefuse says whether to offer turning a hand-in down: to a person, while
// it is what makes the task verified, or what its next try starts from. The
// desk decides whether they may.
function canRefuse(t, a) {
  const counts = (t.state === "verified" || waitsToGoOut(t)) && a.verified && !a.rejected && a.specHash === t.specHash;
  return tools.has("desk_reject") && a.handin && (counts || a.handin === t.startsFrom);
}

// refuseBox asks for the reason and then turns a hand-in down. Nobody can
// take that back, so it takes a second press.
function refuseBox(t, a) {
  const r = refusing;
  if (!r || r.handin !== a.handin) return el("div", {}, el("button", { class: "btn", type: "button", text: "Turn it down…", onclick: () => { refusing = { handin: a.handin, reason: "", busy: false, error: "" }; refused = null; render(); } }));
  const go = el("button", { class: "btn bad", type: "button", text: r.busy ? "Turning it down…" : "Turn it down for good", onclick: async () => {
    r.busy = true; r.error = ""; render();
    try {
      await call("desk_reject", { problem, handin: a.handin, reason: r.reason.trim() });
      refused = { task: t.task, patch: a.patch }; refusing = null;
      await reload();
    } catch (e) { r.error = e.message; r.busy = false; }
    render();
  } });
  const ready = () => { go.disabled = r.busy || !r.reason.trim(); };
  ready();
  return el("div", { class: "refuse" },
    el("label", {}, el("b", { text: "What is wrong with it?" }), el("textarea", { rows: 3, maxlength: 1000, "data-keep": "refuse", disabled: r.busy, placeholder: status.untested ? "What isn't right yet" : "It only suits the tests, because…", text: r.reason, oninput: (e) => { r.reason = e.target.value; ready(); } })),
    el("p", { class: "muted", text: (a.rejected ? "Whoever takes the task next reads this, instead of starting from this change." : "Whoever takes the task next reads this. The task goes back to the agents, unless another hand-in passed too.") + " This can't be taken back" + (changeId(a.patch) ? "." : ", and the pull request stays open until you close it.") }),
    r.error ? el("div", { class: "banner err", role: "alert", text: r.error }) : null,
    el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", disabled: r.busy, text: "Cancel", onclick: () => { refusing = null; render(); } })));
}

function attemptRow(a, n, t) {
  const no = a.rejected, [how, kind] = howEnded(a);
  const at = a.ended ? "ended " + ago(a.ended) : a.started ? "started " + ago(a.started) : "";
  return el("div", { class: "attempt o-" + kind },
    el("div", {}, el("b", { text: n ? `Try ${n}: ${how}` : "No try: its agent was stopped or couldn't work" }), " ", el("span", { class: "seat " + a.seat, text: seatName[a.seat] || a.seat })),
    el("span", { class: "muted", text: [who(a), a.model, a.tokens ? tok(a.tokens) + " tokens" : "", at].filter(Boolean).join(" · ") }),
    stopped(a) ? a.note ? el("span", { text: a.note }) : null : a.why ? el("span", { text: "Why: " + a.why.replace(/_/g, " ") + (a.note ? `, "${a.note}"` : "") }) : silent(a) ? el("span", { text: "The desk stopped hearing from it, so the task went back to the others." }) : a.note ? el("span", { text: `"${a.note}"` }) : null,
    upheldLine(a),
    // Which checks refused it: the desk tells whoever made the hand-in.
    (a.failed || []).map((f) => el("span", { text: `Didn't pass ${checkText[f.check] || f.check}${f.detail ? ": " + f.detail : ""}` })),
    changeId(a.patch) ? changeLink(a.patch, "", "try") : a.patch ? el("span", {}, "Pull request: ", safeLink(a.patch, a.patch)) : a.handin && !status.untested ? el("span", { class: "mono", text: "Hand-in " + a.handin }) : null,
    no ? el("span", { text: no.broke ? `It passed its own tests, and then broke others on the branch ${ago(no.at)}: ${no.broke.join(", ")}. ${no.reason || ""}` : no.conflictsWith ? `It passed its tests, and then stopped merging ${ago(no.at)}. ${no.reason}${a.handin === t.startsFrom ? " Whoever takes the task next starts from it." : ""}`
      : no.commit ? `It passed its tests, but its merge was reverted ${ago(no.at)} by commit ${no.commit.slice(0, 12)}${no.reason ? `: "${no.reason}"` : ""}`
      : no.takenBack ? `It passed its tests, but ${who(a)} took it back ${ago(no.at)}: "${no.reason}"`
      : `It passed its tests, but ${no.opinion ? "two agents" : personName(no.by)} turned it down ${ago(no.at)}: "${no.reason}"` }) : null,
    (a.readings || []).map((r) => readingRow(r, who)),
    canRefuse(t, a) ? refuseBox(t, a) : null);
}

// pullName is a pull request's short name, such as "pull request 464".
function pullName(u) { const m = /\/pull\/(\d+)$/.exec(u); return m ? "pull request " + m[1] : u; }

function startWith(a) {
  const n = (a.readFirst || []).length;
  return n ? `, starting with the ${n === 1 ? "place" : n + " places"} that the checker names.` : ".";
}

// reviewBox helps whoever merges a finished pull request: how much of its new
// code the tests run, and the places to read first. Neither says that
// something is wrong, so nothing here looks like a failure.
const allPlaces = new Set(); // tasks whose whole list is open
const FIRST = 5;
function reviewBox(t, a) {
  const look = a.reason === "look-waiting";
  const places = a.readFirst || [], open = allPlaces.has(t.task);
  const kinds = [...new Set(places.map((p) => p.kind))];
  const shown = open ? places : places.slice(0, FIRST);
  return el("div", { class: "banner info review" },
    el("div", {}, el("b", { text: look ? "It waits for the owner's look. " : "Ready for a person to review and merge. " }), named(withoutIds(a.detail))),
    coverageBar(a.coverage),
    el("div", {}, changeLink(a.pull, "Open " + pullName(a.pull), "review")),
    places.length ? [el("b", { text: "Read these places first" }),
      el("span", { class: "muted", text: "The tests can't say whether they are right. None is a fault by itself." })] : null,
    kinds.map((k) => {
      const list = shown.filter((p) => p.kind === k);
      return list.length ? el("div", { class: "places" }, el("span", { class: "kind", text: placeText[k] || k }), list.map(placeRow)) : null;
    }),
    places.length > FIRST ? el("div", {}, el("button", { type: "button", class: "btn", "aria-expanded": open ? "true" : "false", text: open ? "Show fewer" : `Show all ${places.length}`,
      onclick: () => { if (open) allPlaces.delete(t.task); else allPlaces.add(t.task); render(); } })) : null,
    look ? tools.has("desk_changes") ? el("div", {}, el("a", { href: lookHref(status, t), text: `Let it on ${status.branch || "the branch"}, or turn it down` })) : null
      : el("div", { text: "If it only suits its tests, turn it down instead of merging it." }));
}

function panel(s) {
  const t = s.tasks.find((x) => x.task === picked);
  if (!t) {
    // Who is helping: every holder now, and everyone with an attempt.
    const people = new Map();
    for (const x of s.tasks) {
      for (const a of (x.attempts || []).filter((w) => !stopped(w))) {
        const k = who(a); const p = people.get(k) || { seat: a.seat, tries: 0, verified: 0, now: "" };
        p.tries++; if (a.verified && (!a.rejected || a.rejected.conflictsWith || a.rejected.broke)) p.verified++; people.set(k, p);
      }
      if (x.holder) { const k = who(x.holder); const p = people.get(k) || { seat: x.holder.seat, tries: 0, verified: 0, now: "" }; p.now = x.title || x.task; people.set(k, p); }
      for (const a of (x.writes || []).filter((w) => !stopped(w))) { const k = who(a); if (!people.has(k)) people.set(k, { seat: a.seat, tries: 0, verified: 0, now: "" }); }
      if (x.writing) { const k = who(x.writing); const p = people.get(k) || { seat: x.writing.seat, tries: 0, verified: 0, now: "" }; p.now = "the tests of " + (x.title || x.task); people.set(k, p); }
    }
    return el("aside", { class: "card panel" }, el("h2", { text: "Who's helping" }),
      people.size ? el("div", { class: "helpers" }, [...people.entries()].map(([k, p]) => el("div", {},
        el("span", {}, el("b", { text: k }), " ", el("span", { class: "seat " + p.seat, text: seatName[p.seat] || p.seat })),
        el("span", { class: "muted", text: p.now ? "on " + p.now : !p.tries ? "wrote tests" : `${p.verified} of ${p.tries} ${s.untested ? "done" : "verified"}` }))))
        : el("p", { class: "muted", text: "Nobody has taken a task yet." }),
      el("p", { class: "muted", text: "Pick a task on the map to see who holds it and every try so far." }));
  }
  const h = t.holder;
  // What the desk counts toward maxAttempts: tries at the locked spec, a stopped one
  // only once there were as many as the task gets tries, none that the desk took back and
  // none that only stopped merging.
  const own = (t.attempts || []).filter((a) => a.specHash === t.specHash && a.outcome !== "revoked" && !(a.rejected && (a.rejected.conflictsWith || a.rejected.broke)));
  const tries = own.length - Math.min(own.filter(stopped).length, s.maxAttempts || Infinity);
  return el("aside", { class: "card panel" },
    el("div", { class: "cardhead" }, el("h2", { text: t.title || t.task }), el("button", { class: "btn", type: "button", text: "Close", onclick: () => { picked = ""; render(); } })),
    el("div", { class: "chips" }, el("span", { class: "chip", text: waitsForPart(t) || forJudge(t).length ? drawnName[stateOf(t)] : forPerson(t).some((a) => a.reason === "too-big") ? reasonText["too-big"] : t.writing || t.state === "waiting-for-lock" && t.wants && !hasTests(t) ? drawnName[t.writing ? "writing" : "to-write"] : waitsToGoOut(t) || t.released ? drawnName[stateOf(t)] : stateName[t.state] || t.state }), t.area ? el("span", { class: "chip", text: t.area }) : null, t.epic ? el("span", { class: "chip", text: epicTitle(s, t.epic) }) : null,
      tries ? el("span", { class: "chip", text: `${tries} of ${s.maxAttempts || "?"} tries` }) : null,
      t.tokens ? el("span", { class: "chip", title: untoldText(t.untold), text: spentText(t) + " tokens" }) : t.untold ? el("span", { class: "chip", title: untoldText(t.untold), text: "tokens not counted" }) : null,
      t.approved && !t.released ? el("span", { class: "chip ok", text: "approved for release" }) : null,
      t.doneAt ? el("span", { class: "chip ok", text: "done " + ago(t.doneAt) }) : null),
    waitsToGoOut(t) && !inParts(t) && tools.has("desk_changes") ? el("div", {}, el("a", { class: "btn", href: "../demo/?" + new URLSearchParams({ problem: s.problem, task: t.task }), text: "See what it does now" })) : null,
    (t.attention || []).map((a) => a.reason === "fault-waiting" ? el("div", { class: "banner err" }, el("b", { text: reasonText[a.reason] + ". " }), named(withoutIds(a.detail)), el("div", {}, el("a", { href: lookHref(s, t), text: "Look at it on the release page" }))) : a.pull ? reviewBox(t, a) : el("div", { class: "banner " + (agentsTurn(a) ? "info" : "err") }, el("b", { text: (reasonText[a.reason] || a.reason) + ". " }), asked(s, a) && t.split ? "An agent asks whether to make it in parts." : withoutIds(a.detail), a.fix && !(asked(s, a) && t.split) ? el("div", {}, el("b", { text: "Fix: " }), fixText(a)) : null, asked(s, a) ? el("div", {}, el("a", { href: "#q-" + a.note, text: "Go to the question" })) : null)),
    upholdBox(t),
    refused && refused.task === t.task ? el("div", { class: "banner ok", role: "status" }, "Turned down.", stillOpen(refused.patch)) : null,
    t.held && t.approved ? el("div", { class: "banner info" }, el("b", { text: "Approved, but it can't go out yet. " }), String(t.held)) : null,
    wantsNote(t),
    partsBox(s, t),
    gapNote(t),
    h ? el("div", { class: "fact" }, el("b", { text: "Right now" }),
      el("div", {}, who(h), " ", el("span", { class: "seat " + h.seat, text: seatName[h.seat] || h.seat }), h.model ? ` · ${h.model}` : "", h.tokens ? ` · ${tok(h.tokens)} tokens so far` : ""),
      h.doing ? el("div", { text: `"${h.doing}"` }) : null,
      el("div", { class: "muted", text: `since ${ago(h.since)} · lease ends ${until(h.expiresAt)} unless it checks in · must finish ${until(h.holdEndsAt)}` })) : null,
    anglesBox(s, t),
    storyBox(s, t),
    t.lockedAfterAttacks && !t.gap ? el("p", { class: "muted", text: `The problem's rules locked its tests after ${rounds(t.lockedAfterAttacks)}: nothing gets past them.` }) : null,
    t.agreed ? el("p", { class: "muted", text: `Two agents have agreed ${t.agreed === 1 ? "once" : t.agreed + " times"} to send its finished work back.` + (t.agreed >= 2 ? " The next objection waits for a person." : "") }) : null,
    writersBox(t),
    inParts(t) && !(t.attempts || []).length ? null : el("h3", { class: "tries", text: "Tries" }),
    inParts(t) && !(t.attempts || []).length ? null : (t.attempts || []).length ? numbered(t.attempts).map(([a, n]) => attemptRow(a, n, t)) : el("p", { class: "muted", text: "No tries yet." }),
    closeBox(t),
    t.spec ? el("p", { class: "muted mono", text: "Spec " + t.spec }) : null);
}

function until(t) {
  const s = Math.round((new Date(t) - Date.now()) / 1000);
  if (s <= 0) return "now";
  if (s < 3600) return `in ${Math.max(1, Math.round(s / 60))}m`;
  return `in ${Math.round(s / 3600)}h`;
}

function render() {
  redraw(draw);
  showAsked();
}

function draw() {
  renderWho();
  tab("toprogress").href = "../progress/" + (problem ? "?problem=" + encodeURIComponent(problem) : "");
  const lk = document.getElementById("tolocks");
  if (lk && problem) lk.href = "../locks/?problem=" + encodeURIComponent(problem);
  const rl = document.getElementById("torelease");
  if (rl && problem) rl.href = "../release/?problem=" + encodeURIComponent(problem);
  const main = document.getElementById("main");
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); status = null; adding = null; added = null; closing = null; crew = null; seen.clear(); load().then(() => { render(); followFeed(); checkFile(); }); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const s = status;
  main.replaceChildren(...[
    config.project ? null : el("div", { class: "row0" }, s ? el("span", { class: "chip", text: s.visibility === "public" ? "Public" : "Members only" }) : null, " ", pick),
    el("div", { class: "cardhead" }, el("h1", { text: config.project ? "Roadmap" : s ? s.title || s.problem : "Shared problem" }), s ? el("div", { class: "chips" }, membersButton(), addButton()) : null),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Its live map shows here") : null,
    s ? el("p", { class: "intro", text: summary(s) }) : null,
    s ? bar(s) : null,
    s ? addBox() : null,
    s ? membersBox() : null,
    s ? fileBox() : null,
    s ? workBox(s) || idleBox(s) || writeBox(s) : null,
    s && s.tasks.length ? viewPick() : null,
    s ? el("div", { class: "split2" + (view === "graph" && !picked ? " solo" : "") }, view === "graph" && s.tasks.length ? graphBox(s) : mapBox(s), panel(s)) : null,
    s ? mattersBox(s) : null,
    s ? needsBox(s) : null,
    s && following && live !== null ? movesBox(s) : s ? checkerCard(s) : null,
    s ? agentsBox(s) : null,
    s ? outlook(s) : null,
    s ? said(s) : null,
    s ? el("p", { class: "muted", text: `Updated ${ago(s.at)}.` + (s.untested ? "" : " A hand-in shows here once it is verified, or to whoever made it.") }) : null,
  ].flat().filter((x) => x != null && x !== false));
}

async function load() {
  try {
    // None yet: one may have opened since.
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem) { error = ""; return; }
    const asked = problem, [s, queue] = await Promise.all([call("desk_status", { problem }),
      // Says which tasks have tests, and what the checker has yet to look at.
      call("desk_locks", { problem }).catch(() => null)]);
    if (asked !== problem) return; // another was picked meanwhile
    if (queue) s.cards = queue.cards || [];
    status = s; error = ""; lastRead = Date.now();
    stateName.merged = drawnName.merged = doneWord(s);
    if (live && feed) Object.assign(status, feedChecks);
    overlay();
  }
  catch (e) { error = e.message; }
}

async function start() {
  // Who is signed in decides which problems there are.
  error = ""; problems = []; problem = ""; status = null; seen.clear();
  followFeed();
  await load();
  render();
  followFeed();
  checkFile();
}

addEventListener("DOMContentLoaded", async () => {
  page.start = start;
  await loadConfig();
  // A link can open one task: ?problem=…&task=….
  picked = new URLSearchParams(location.search).get("task") || "";
  await start();
  // Without the live feed, read the status again every few seconds. With
  // it, only now and then, for what no move tells: tokens and what agents say.
  setInterval(async () => {
    if (document.visibilityState !== "visible" || (live && Date.now() - lastRead < 30000)) return;
    await reload(); followFeed();
  }, 8000);
  // A page nobody looks at doesn't hold a stream open.
  document.addEventListener("visibilitychange", async () => {
    if (document.visibilityState === "visible") await reload();
    followFeed();
  });
});
