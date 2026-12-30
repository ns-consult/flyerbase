// The lock queue page. It reads the queue with desk_locks, a card with
// desk_card, and locks with desk_confirm (common.js calls them).
"use strict";

let problems = [], problem = "", queue = null, done = "";
// Kept across refreshes, by card id.
let byHand = false; // where the rules lock, whether the boxes to lock by hand are open
const picked = new Map(), opened = new Map(), views = new Map(), showing = new Map();
// For a card locked with a known gap: the wrong fixes read, by sha256, and
// why they are no reason to wait.
const fixesRead = new Map(), whys = new Map();
let busy = false, note = "";
// The live feed: whether it is connected, how to stop it, which problem it
// follows, and its tasks as last heard.
let tell = ""; // what to tell an agent that should attack the tests
let atWork = []; // what the problem's agents do, from the live feed
let live = false, stopFeed = null, following = "", tasksHeard = "";
page.signedIn = () => tools.has("desk_confirm") ? "Signed in. You can lock specs." : "Signed in with a token that can't lock (an agent's?).";

// What the page shows for each queue state, in the queue's order.
const stateLabel = { ready: "ready", "read-first": "read first", gap: "to decide on", blocked: "can't lock yet", unchecked: "not checked yet" };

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
    el("div", {}, el("h2", { text: "Ready to lock together" }), el("span", { class: "muted", text: "low risk, and nothing found that blocks the lock" })),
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
        el("span", { class: "muted", text: proofLine(c) }), earlierLine(c),
        c.yours ? el("span", { class: "chip yours", text: "You wrote this; someone else locks it" }) : null,
        c.summary ? el("details", {}, el("summary", { text: "The whole card" }), el("pre", { class: "summary", text: named(c.summary) }), recordsLater(c)) : null),
      el("span", { class: "meta", text: [c.testFiles ? `${c.testFiles.length} test file${c.testFiles.length > 1 ? "s" : ""}` : "", c.agent ? `drafted by ${agentName(c.agent)}` : ""].filter(Boolean).join(" · ") }));
  }));
}

function proofLine(c) {
  return [c.attacks ? `survived ${c.attacks} attack${c.attacks > 1 ? "s" : ""} by a lock assistant` : "", c.warnings ? `${c.warnings} warning${c.warnings > 1 ? "s" : ""}` : "no findings", c.since ? "checked " + ago(c.since) : ""].filter(Boolean).join(" · ");
}


// recordLine puts a record in words. A wrong hand-in got through when it
// passed the locked tests and then failed the hidden ones, or a person turned
// it down, or its merge was reverted.
function recordLine(r) {
  if (!r.specs) return "none of the specs it attacked is locked yet";
  return `${r.specs} locked spec${r.specs === 1 ? "" : "s"} attacked, ${r.escaped || 0} let a wrong hand-in through`;
}

// recordsBox shows how the lock assistants on a card have done so far. The
// desk sends it to the problem's owner and lockers only.
function recordsBox(v) {
  const rs = (v && v.records) || [];
  if (!rs.length) return null;
  return el("div", { class: "records" }, el("b", { text: "Who attacked it" }), rs.map((r) =>
    el("div", {}, el("span", { text: agentName(r.agent, rs.some((x) => x.agent !== r.agent && agentName(x.agent) === agentName(r.agent))) }), el("span", { class: "muted", text: [r.model, recordLine(r)].filter(Boolean).map((x) => " · " + x).join("") }),
      r.escaped ? el("span", { class: "chip warn", text: "read it closely" }) : null)));
}

// recordsLater reads a ready card's records when someone opens it.
function recordsLater(c) {
  const slot = el("div", {}, recordsBox(views.get(c.card)));
  if (canLock() && c.attacks && !views.has(c.card)) {
    queueMicrotask(() => slot.parentElement && slot.parentElement.addEventListener("toggle", () =>
      view(c.card).then((v) => slot.replaceChildren(...[recordsBox(v)].filter(Boolean))).catch(() => {}), { once: true }));
  }
  return slot;
}

// yourRecord is the reader's own record as a locker, which only they get.
function yourRecord() {
  const y = queue && queue.yourLocks;
  if (!y || !y.specs) return null;
  return el("p", { class: "muted", text: `You have locked ${y.specs} spec${y.specs === 1 ? "" : "s"} here. ` + (y.escaped
    ? `${y.escaped} let a wrong hand-in through: it passed the locked tests, then failed the hidden ones, was turned down by a person or was reverted.` : "None has let a wrong hand-in through.") });
}

// facts sums up what the spec check proved, from the card's body.
function facts(b) {
  const tests = b.tests || [], fakes = b.fakes || [];
  const failed = tests.filter((t) => (t.results || []).every((r) => r === "fail")).length;
  // A fake no test had a say on was neither caught nor missed.
  const caught = fakes.filter((f) => f.caught).length, untested = fakes.filter((f) => f.untested).length;
  const ran = fakes.length - untested;
  return el("div", { class: "facts" },
    el("div", { class: "fact" }, el("b", { text: "Fails on main" }), `${failed} of ${tests.length} tests, every one of ${b.runs || 0} runs`),
    el("div", { class: "fact" }, el("b", { text: "Fake fixes caught" }), (ran ? `${caught} of ${ran}` : "none tried") + (untested ? `, ${untested} couldn't be tested` : "")),
    el("div", { class: "fact" }, el("b", { text: "Clauses with a test" }), `${(b.clauses || []).filter((c) => (c.tests || []).length).length} of ${(b.clauses || []).length}`),
    el("div", { class: "fact" }, el("b", { text: "Allowed paths" }), (b.allowedPaths || []).join(", ") || "any"));
}

function runsOf(results) {
  return el("span", { class: "runs", "aria-label": results.join(", ") }, results.map((r) => el("span", { class: "r-" + r, title: r })));
}

// The spec check's findings, by its names for them.
const findingText = {
  "no-such-test": "a test isn't there", "passes-on-base": "a test passes already", flaky: "a test isn't steady", "base-fails": "main fails another test",
  "changes-files": "the tests change the repository's files", "rerun-differs": "a test comes out differently when made to fail",
  "fake-passes": "a wrong fix gets past the tests", "same-family": "attacked by the writer's own model family",
  "never-runs": "a test never ran", "skips-on-base": "a test skips on main", "no-build-on-base": "doesn't build on main", "unlisted-test": "a failing test isn't on the list",
  "fake-passes-must-pass": "a wrong fix was caught only by other tests", "fake-untested": "a wrong fix couldn't be tested", "no-fakes": "no wrong fixes were tried",
  "no-clauses": "nothing says when it is done", "unmapped-clause": "a clause has no test", "clause-test-not-must-pass": "a clause's test needn't pass",
  "unmapped-test": "a test checks no clause", "family-unknown": "model family not known", "assistant-flag": "a lock assistant's doubt",
  "demo-prints-nothing": "the before and after has no before",
  "demo-story-not-printed": "the demo's story shows a line that wasn't printed",
  "takes-a-place": "it would replace a file of the repository", "drops-tests": "tests of the repository go away",
  "changes-tests": "it changes tests of the repository", "shows-nothing": "the objection's test shows nothing",
  "slow-tests": "its tests take long",
};

// reasonsBox says why a spec is risky. A lock assistant's own verdict on the
// tests is among them. What each one flagged has its own rows in notesBox.
function reasonsBox(b) {
  const rs = (b.risk && b.risk.reasons || []).filter((r) => !/^lock assistant \S+ flagged /.test(r));
  return rs.length ? el("ul", {}, rs.map((r) => el("li", { text: named(r).replace(/^lock assistant/, "Lock assistant") }))) : null;
}

// findingRow is one finding with its fix.
function findingRow(f) {
  return el("div", { class: "finding" },
    el("div", {}, el("span", { class: f.blocks ? "chip warn" : "chip", text: findingText[f.kind] || f.kind }), f.subject ? el("span", { class: "mono", text: " " + named(f.subject) }) : null),
    el("span", { text: named(f.detail) }), f.fix ? el("span", { class: "fix" }, el("b", { text: "Fix:" }), named(f.fix)) : null);
}

// notesBox lists what the spec check found that doesn't block the lock, for
// whoever decides on it.
function notesBox(b) {
  const fs = (b.findings || []).filter((f) => !f.blocks);
  return fs.length ? el("div", {}, el("b", { text: "Worth knowing, though it doesn't block the lock" }), fs.map(findingRow)) : null;
}

// earlierLine says what became of the wrong fixes that got past earlier
// versions of a spec.
function earlierLine(c) {
  const fs = c.earlier || [];
  if (!fs.length) return null;
  const n = (now) => fs.filter((f) => f.now === now).length;
  const parts = [[n("caught"), "caught now"], [n("passes"), "still not caught"], [n("untested"), "not tested against this version"]];
  return el("span", { class: n("passes") ? "hint" : "muted", text: `Wrong fixes that got past an earlier version: ${parts.filter(([k]) => k).map(([k, t]) => `${k} ${t}`).join(", ")}.` });
}

// How a fake games the tests, by its kind.
const kindLabel = { "hard-coded": "hard-codes the expected answers", "special-case": "handles only the tested cases", stub: "leaves the work out" };

// tabs shows files one at a time under their names. An item is {key, label,
// content}; seen holds the keys already opened, and open is told of a new one.
function tabs(card, label, items, seen, open) {
  const shown = items.find((i) => i.key === showing.get(card));
  return [el("div", { class: "files", role: "group", "aria-label": label }, items.map((i) => el("button", {
    class: "file" + (seen && seen.has(i.key) ? " seen" : ""), type: "button", "aria-pressed": shown === i ? "true" : "false",
    text: (seen ? (seen.has(i.key) ? "✓ " : "○ ") : "") + i.label,
    onclick: () => { if (open) open(i.key); showing.set(card, shown === i ? "" : i.key); render(); } }))),
  shown ? (shown.diff ? diffBox(shown.content) : el("pre", { class: "code", text: shown.content })) : null];
}

const fileItems = (v) => (v.files || []).map((f) => ({ key: f.opened, label: f.path, content: f.content }));
// A patch without its sha256 (an older desk) is told apart by its attack and name.
const fixItems = (v) => once((v.fakePatches || []).map((f) => ({ key: f.sha256 || f.attack + "/" + f.name, label: f.name, content: f.patch, diff: true, kind: f.kind })), (f) => f.key);

function remember(map, card, key) { map.set(card, new Set(map.get(card)).add(key)); }

// gapBox is a card that only wrong fixes nobody's tests catch keep from
// being locked. A person may accept them, once they have read the tests and
// each of those fixes and said why they are no reason to wait.
function gapBox(c) {
  const v = views.get(c.card);
  if (!v) view(c.card).then(render).catch(() => {});
  const gaps = once(c.acceptable, (g) => g.patch), n = gaps.length;
  const head = () => el("div", { class: "cardhead" },
    el("div", {}, el("h2", { text: c.taskTitle || c.task }), el("div", { class: "chips" },
      el("span", { class: "chip warn", text: `${n} wrong fix${n > 1 ? "es get" : " gets"} past its tests` }),
      c.risk ? el("span", { class: "chip" + (c.risk === "low" ? "" : " high"), text: c.risk + " risk" }) : null,
      c.yours ? el("span", { class: "chip yours", text: "You wrote this; someone else locks it" }) : null)));
  if (!v) return el("section", { class: "card gap" }, head(), el("p", { class: "muted", text: "Reading the card…" }));

  const files = fileItems(v), patches = fixItems(v);
  const fixes = gaps.map((g) => patches.find((p) => p.key === g.patch)).filter(Boolean);
  const seenFiles = opened.get(c.card) || new Set(), seenFixes = fixesRead.get(c.card) || new Set();
  const left = files.filter((f) => !seenFiles.has(f.key)).length + fixes.filter((f) => !seenFixes.has(f.key)).length;
  const hidden = n - fixes.length, mine = canLock() && !c.yours;
  const why = () => (whys.get(c.card) || "").trim();
  const btn = mine && !hidden ? el("button", { class: "btn pri", type: "button",
    onclick: () => confirm([{ card: c.card, cardHash: v.hash, opened: files.map((f) => f.key), accepted: gaps.map((g) => g.patch), why: why() }]) }) : null;
  const hint = el("span", { class: "hint" });
  // The button follows the reason as it is typed, without drawing the page
  // again under the cursor.
  const ready = () => {
    if (!btn) return;
    btn.disabled = busy || left > 0 || !why();
    btn.textContent = left ? `Open ${left} more to lock` : why() ? "Accept and lock" : "Say why to lock";
    hint.textContent = left ? "The desk refuses this lock until you have opened every wrong fix and every test file." : "";
    hint.hidden = !left;
  };
  ready();
  const b = v.body || {};
  // What is left to do, as numbered steps down to the button.
  const step = (k, title, items, seen) => el("b", { class: "gapstep" }, mine && !hidden ? `${k}. ` : "", title,
    mine && !hidden && seen ? el("span", { class: "muted", text: ` · ${items.filter((f) => seen.has(f.key)).length} of ${items.length} opened` }) : null);
  return el("section", { class: "card gap" }, head(),
    wantsNote(v),
    b.objective ? el("p", { text: b.objective }) : null,
    reasonsBox(b), facts(b), notesBox(b), earlierLine(c), recordsBox(v),
    step(1, mine && !hidden ? (n > 1 ? "Open each wrong fix" : "Open the wrong fix") : n > 1 ? "The wrong fixes" : "The wrong fix", fixes, seenFixes),
    fixes.filter((f) => kindLabel[f.kind]).map((f) => el("span", { class: "muted", text: `${f.label} ${kindLabel[f.kind]}.` })),
    tabs(c.card, "Wrong fixes", fixes, mine ? seenFixes : null, (k) => remember(fixesRead, c.card, k)),
    hidden ? el("p", { class: "hint", text: `${hidden} of ${n} can't be shown to you, so you can't accept ${n > 1 ? "them" : "it"} here.` }) : null,
    step(2, mine && !hidden ? (files.length > 1 ? "Open each test file" : "Open the test file") : "The tests", files, seenFiles),
    tabs(c.card, "Test files", files, mine ? seenFiles : null, (k) => remember(opened, c.card, k)),
    btn ? el("label", {}, step(3, "Why is it fine to lock anyway?"),
      el("textarea", { rows: 3, maxlength: 1000, placeholder: "Write or paste your reason here. It is kept with the lock.", disabled: busy, text: whys.get(c.card) || "",
        oninput: (e) => { whys.set(c.card, e.target.value); ready(); } })) : null,
    btn ? el("div", { class: "chips" }, btn, hint) : null,
    canLock() ? null : el("p", { class: "banner info", text: "To accept this, sign in at the top right. A box for your reason and the lock button then show here." }));
}

function readFirstBox(c) {
  const v = views.get(c.card), seen = opened.get(c.card) || new Set();
  const files = v ? v.files || [] : [];
  const left = files.filter((f) => !seen.has(f.opened)).length;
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
  box.append(...[
    reasonsBox(b),
    wantsNote(v),
    b.objective ? el("p", { text: b.objective }) : null,
    facts(b),
    notesBox(b),
    recordsBox(v),
    earlierLine(c),
    ...tabs(c.card, "Test files", fileItems(v), seen, (k) => remember(opened, c.card, k)),
    left && canLock() ? el("p", { class: "hint", text: "The desk refuses this lock until you have opened every test file." }) : null].filter((x) => x != null && x !== false));
  return box;
}

const hasGap = (c) => c.state === "blocked" && (c.acceptable || []).length > 0;

function blockedBox() {
  const list = cardsIn("blocked").filter((c) => !hasGap(c));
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
        fs.map(findingRow),
        earlierLine(c),
        v && fixItems(v).length ? [el("span", { class: "muted", text: "Wrong fixes that got past its tests, for the next version to catch:" }), ...tabs(c.card, "Wrong fixes", fixItems(v))] : null,
        tests.map((t) => el("div", { class: "muted" }, `${t.test} on main (green: failed, as it should)`, runsOf(t.results || []))),
        el("span", { class: "muted", text: "A new version of the spec comes back through this queue." })));
    }));
}

// unattacked says that a spec with no card yet waits for an agent to attack it. Not one
// that follows the last attack on its task's tests, where nobody attacks that.
const unattacked = (c) => c.state === "unchecked" && !c.attacks && !c.closes;

// uncheckedBox lists the specs with no card yet, in two parts: those no
// agent has attacked, which nobody may be working on, and the others,
// which the checker works on by itself.
function uncheckedBox() {
  const part = (title, about, list, line, more) => !list.length ? null : el("section", { class: "card" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: title }), el("span", { class: "muted", text: about }))),
    list.map((c) => el("div", { class: "waiting" }, el("span", { class: "dot d-unchecked" }),
      el("span", {}, el("b", { text: c.taskTitle || c.task }), " · " + line(c)))), more);
  const list = cardsIn("unchecked"), on = queue ? checkerOn(queue).filter((x) => x.for === "card") : [];
  const at = (c) => atWork.find((a) => a.doing === "attacking" && a.task === c.task);
  const fresh = list.filter(unattacked);
  const its = on.map((x) => [x, list.find((c) => c.task === x.task)]).filter(([, c]) => c);
  return [
    its.length ? el("section", { class: "card" }, its.map(([x, c]) => checkerLine(x, c.taskTitle || c.task))) : null,
    part("Waiting for an attack", "an agent of another model family than the writer's first tries to cheat these tests: the desk's own, if it runs one, or a member's",
      fresh, (c) => { const a = at(c); return a ? `${begin(agentName(a.agent || a.holder))} started attacking it ${ago(a.since)}` : `written ${ago(c.since)}`; }, tell && fresh.some((c) => !at(c)) ? el("div", {}, el("span", { class: "muted", text: "To have one of your agents do it, tell it:" }), tellLine(tell)) : null),
    part("Being checked", "the checker runs the tests and every attack, then writes the card",
      list.filter((c) => !unattacked(c)), (c) => (c.closes ? "nobody attacks this version any more" : `attacked ${c.attacks} time${c.attacks > 1 ? "s" : ""}`) + (on.some((x) => x.task === c.task) ? ", on it now" : ""))];
}

// rulesBox lists the checked specs where the problem's rules lock, with what
// they make of each. Nobody has to act on any of them.
const rulesText = {
  lock: "the rules lock it within a minute", "attack-again": "too few wrong fixes ran to say how strong it is, so it waits for an attack",
  rewrite: "back to the tests' writer, for a stronger version",
};
function rulesBox() {
  const list = queue.cards.filter((c) => c.state !== "unchecked");
  if (!list.length) return null;
  return el("section", { class: "card" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Checked, and in the rules' hands" }), el("span", { class: "muted", text: "nobody has to do anything here" })),
      canLock() ? el("button", { class: "btn", type: "button", "data-keep": "by-hand", "aria-expanded": byHand ? "true" : "false", text: byHand ? "Hide the cards" : "Look at the cards or lock one yourself", onclick: () => { byHand = !byHand; render(); } }) : null),
    list.map((c) => el("div", { class: "waiting" }, el("span", { class: "dot d-" + (c.rules === "lock" ? "ready" : c.rules === "rewrite" ? "blocked" : "unchecked") }),
      el("span", {}, el("b", { text: c.taskTitle || c.task }), ` · ${rulesText[c.rules] || "waits while somebody works on its task"}`,
        c.round ? el("span", { class: "muted", text: ` · ${c.round} of at most ${queue.lockAfterAttacks} attacked version${queue.lockAfterAttacks === 1 ? "" : "s"}` }) : null))));
}

function render() { redraw(draw); }

function draw() {
  renderWho();
  document.getElementById("toprogress").href = "../progress/" + (problem ? "?problem=" + encodeURIComponent(problem) : "");
  const mp = document.getElementById("tomap");
  if (mp && problem) mp.href = "../problems/?problem=" + encodeURIComponent(problem);
  const rl = document.getElementById("torelease");
  if (rl && problem) rl.href = "../release/?problem=" + encodeURIComponent(problem);
  const main = document.getElementById("main");
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); reset(); load().then(() => { render(); followFeed(); }); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const title = (problems.find((p) => p.id === problem) || {}).title || problem;
  const gaps = (queue ? queue.cards : []).filter(hasGap);
  const rules = queue && queue.lockAfterAttacks, hands = !rules || byHand && canLock();
  const counts = ["ready", "read-first", "blocked", "unchecked"].map((s) => [s, cardsIn(s).length - (s === "blocked" ? gaps.length : 0)]);
  counts.splice(2, 0, ["gap", gaps.length]);
  main.replaceChildren(...[
    el("div", {}, el("span", { class: "muted", text: title }), " ", pick),
    el("h1", { text: "Tests to lock" }),
    rules ? el("p", { class: "intro", text: `This problem's rules lock its tests, so no person has to. An agent attacks each version of them, and one that nothing gets past is locked. After ${rounds(rules)} at most, ${queue.closeGaps ? "nobody attacks the next one and it is locked" : "they are locked all the same"}, and what still gets past stays on the record.` }) : el("p", { class: "intro", text: "Agents work unsupervised once a spec is locked, so a person who didn't write it confirms it first. The spec check already ran each test against main, against fake fixes, and over and over. Safe ones lock together; risky ones need you to read the tests." }),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    done ? el("div", { class: "banner ok", role: "status", text: done }) : null,
    queue && !rules ? el("div", { class: "stats" }, counts.map(([s, n]) => el("div", { class: "stat" }, el("span", { class: "dot d-" + s }), el("b", { text: n }), el("span", { class: "muted", text: stateLabel[s] })))) : null,
    yourRecord(),
    !problem && !error ? noProblem("Specs waiting for a lock show here") : null,
    queue && !queue.cards.length ? el("div", { class: "banner info", text: "Nothing is waiting for a lock." }) : null,
    rules ? rulesBox() : null,
    hands && canLock() && queue && queue.cards.some((c) => c.state === "ready" || c.state === "read-first") ?
      el("label", { class: "muted" }, "A note on each lock (optional)", el("textarea", { rows: 1, maxlength: 200, text: note, oninput: (e) => { note = e.target.value; } })) : null,
    hands ? [readyBox(), cardsIn("read-first").map(readFirstBox)] : null, hands && gaps.length ? el("div", {}, el("h2", { text: "Needs a person's decision" }),
      el("p", { class: "intro", text: "Wrong fixes get past these tests, so an agent could hand one in and pass. If one could plausibly write it, leave the card: a new version of the tests is the better answer. If it is too far-fetched to wait for, accept it below, with your reason on the record." })) : null,
    hands ? [gaps.map(gapBox), blockedBox()] : null, uncheckedBox()].flat(3).filter((x) => x != null && x !== false));
}

function reset() { queue = null; byHand = false; done = ""; error = ""; views.clear(); }

async function load() {
  try {
    // None yet: one may have opened since.
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem) { error = ""; return; }
    queue = await call("desk_locks", { problem }); error = "";
    tell = "";
    if (queue.cards.some(unattacked)) {
      // The page does without the line if this can't be read.
      const s = await call("desk_status", { problem }).catch(() => ({}));
      tell = (s.tasks || []).flatMap((t) => t.attention || []).map((a) => a.tell).find(Boolean) || "";
    }
    // A card written again, under its old id, has to be read again.
    for (const c of queue.cards) {
      const v = views.get(c.card);
      if (v && v.hash !== c.hash) for (const m of [views, opened, fixesRead, showing]) m.delete(c.card);
    }
  }
  catch (e) { error = e.message; }
}

// typing says whether someone writes in a text box, which drawing the page
// again would take the cursor out of. The next round draws it.
const typing = page.typing = () => document.activeElement instanceof HTMLTextAreaElement;

// refreshQueue reads the queue again, keeping what was picked and opened.
let reading = false, again = false, later = 0;
async function refreshQueue() {
  if (busy) return;
  if (reading) { again = true; return; }
  reading = true;
  do { again = false; await load(); if (!typing()) render(); if (again) await wait(700); } while (again);
  reading = false;
}

// onFeed takes the live feed: a task that moved or needs something else has
// changed the queue; otherwise only the checker got further.
function onFeed(f) {
  const tasks = JSON.stringify(f.tasks || {}), moved = tasksHeard && tasks !== tasksHeard;
  tasksHeard = tasks;
  if (queue) { queue.checks = f.checks; queue.checking = f.checking || null; }
  atWork = Object.values(f.agents || {});
  // What the desk reads can trail the feed by a moment, so ask once more.
  if (moved) { refreshQueue(); clearTimeout(later); later = setTimeout(refreshQueue, 4000); }
  else if (!typing() && !busy) render();
}

// followFeed follows the problem's live feed while someone looks. A desk
// without one answers 404, and the page keeps to its own rounds.
function followFeed() {
  const want = document.visibilityState === "visible" ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want; live = false; tasksHeard = ""; atWork = [];
  if (want) stopFeed = follow("v1/listen?" + new URLSearchParams({ doc: "feeds/" + want }), onFeed, (on) => { live = !!on; });
}

async function start() {
  // Who is signed in decides which problems there are.
  problems = []; problem = "";
  reset();
  followFeed();
  await load();
  render();
  followFeed();
}

addEventListener("DOMContentLoaded", async () => {
  page.start = start;
  await loadConfig();
  await start();
  // The live feed tells of most changes. The rest, such as an attack on a
  // spec that had one, is read now and then.
  let rounds = 0;
  setInterval(() => { if (document.visibilityState === "visible" && (!live || ++rounds % 3 === 0)) refreshQueue(); }, 20000);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") refreshQueue();
    followFeed();
  });
});
