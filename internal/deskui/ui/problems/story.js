// Why a task's tests got stronger (docs/problems.md, "How a task's tests got
// stronger"): each version of them, who attacked it, which wrong fixes got past
// it, and what the next version checks because of that. The desk tells it with
// desk_history. Shown in the task's panel, where a person asks for it.
// Uses ../shared/common.js, and problem, render, shared and cardOf.
"use strict";

// What the page has read of one task: {task, data, error, at, busy}, and which of its
// parts are open, by key, as the page draws itself again at any time.
let story = null;
const storyOpen = new Set(), storyCode = new Map(); // code: key → {patch, error}

const count = (n, one, many) => `${n} ${n === 1 ? one : many || one + "s"}`;
const listed = (l) => l.length < 2 ? l.join("") : l.slice(0, -1).join(", ") + " and " + l[l.length - 1];

// plainName reads a wrong fix's name, no-backoff-and-fatal-5xx, or a test's,
// TestWatchDataConnectsAgain, as words.
function plainName(name) {
  const s = String(name || "").replace(/^Test_?(?=.)/, "").replace(/([a-z0-9])([A-Z])/g, "$1 $2").replace(/([A-Z])([A-Z][a-z])/g, "$1 $2").replace(/[-_/]+/g, " ").trim();
  return s.split(" ").map((w, i) => /^[A-Z0-9]{2,}$/.test(w) ? w : i ? w.toLowerCase() : w[0].toUpperCase() + w.slice(1)).join(" ");
}

const maker = (x) => x.agent ? agentName(x.agent, shared(x.agent)) : personName(x.writer);

// wordsOf finds what an attacker's note says about one of its wrong fixes, as in
// "flat-retry (good faith: waits 200 ms each time)": its words, and whether it calls it a
// mistake that somebody could make in good faith or a cheat.
function wordsOf(note, name) {
  const text = String(note || "");
  let at = -1, end;
  do {
    at = text.indexOf(name, at + 1);
    if (at < 0) return { says: "", kind: "" };
    end = at + name.length;
  } while (/[\w-]/.test(text[at - 1] || "") || !/^\s*\(/.test(text.slice(end)));
  const from = text.indexOf("(", end) + 1;
  let deep = 1, to = from;
  for (; to < text.length && deep; to++) deep += text[to] === "(" ? 1 : text[to] === ")" ? -1 : 0;
  const inside = text.slice(from, deep ? to : to - 1).trim(), m = /^(good[- ]faith|cheat)\b(?:\s*:\s*|\s*$)/i.exec(inside);
  return { says: inside.slice(m ? m[0].length : 0).trim(), kind: !m ? "" : m[1][0].toLowerCase() === "g" ? "mistake" : "cheat" };
}

// noticedBy names the tests that caught a wrong fix, from what the checker said:
// "./calc TestAdd failed; ./calc TestSub failed".
function noticedBy(detail) {
  const names = [...String(detail || "").matchAll(/(Test\S*) failed/g)].map((m) => plainName(m[1]));
  if (!names.length) return withoutIds(detail);
  return `Noticed by: ${names.slice(0, 3).join("; ")}${names.length > 3 ? "; and more" : ""}.`;
}

async function readStory(task) {
  const mine = story = { task, data: story && story.task === task ? story.data : null, error: "", at: Date.now(), busy: true };
  try { mine.data = await call("desk_history", { problem, task }); } catch (e) { mine.error = e.message; }
  mine.busy = false;
  if (story === mine) render();
}

// keptOpen is a part that a reader opens, which stays open when the page draws
// itself again.
function keptOpen(key, title, ...kids) {
  const d = el("details", { open: storyOpen.has(key) }, el("summary", { text: title }), ...kids);
  d.addEventListener("toggle", () => { if (d.open) storyOpen.add(key); else storyOpen.delete(key); });
  return d;
}

// storyFakes counts what became of the wrong fixes that got past some version:
// past, and of those caught and through by now. The rest nobody has tried again.
function storyFakes(versions) {
  const past = versions.flatMap((v) => (v.attacks || []).flatMap((a) => once(a.fakes || [], (f) => f.patch))).filter((f) => f.then === "passes");
  const l = once(past, (f) => f.patch);
  return { past: l.length, caught: l.filter((f) => f.now === "caught").length, through: l.filter((f) => f.now === "passes").length };
}

// storyLine is the whole story in two sentences.
function storyLine(versions) {
  const tried = versions.flatMap((v) => v.attacks || []), n = storyFakes(versions), last = versions[versions.length - 1];
  if (!tried.length) return "Nobody has attacked its tests yet. An attack writes fixes that are wrong on purpose, to see whether the tests notice.";
  if (!n.past) return tried.every((a) => (a.fakes || []).every((f) => f.then === "waits")) ? "Its tests were attacked. The checker still has to try the wrong fixes."
    : "Its tests were attacked, and no wrong fix got past them.";
  const got = `${count(n.past, "wrong fix", "wrong fixes")} got past its tests.`;
  const left = n.past - n.caught - n.through, stay = n.past - n.caught;
  if (last.lockedAt && stay) return `${got} ${n.caught ? `The tests catch ${n.caught} of them now. ` : ""}${stay} still ${stay === 1 ? "gets" : "get"} past the locked tests, which is known.`;
  if (n.caught === n.past) return `${got} ${n.past === 1 ? "The tests catch it now." : "The tests catch all of them now."}`;
  if (left === n.past) return `${got} ${versions.length > 1 && !last.card ? "Newer tests are written, and the checker still has to try them on " + (n.past === 1 ? "it." : "them.") : "Stronger tests have to come next."}`;
  return `${got} The tests catch ${n.caught} of them now` + (n.through ? `, ${n.through} still ${n.through === 1 ? "gets" : "get"} past` : "") + (!left ? "" : last.card ? `, and ${left} got past the newest ones` : `, and the checker still has to try ${left}`) + ".";
}

async function showCode(key, card, attack, fake) {
  storyCode.set(key, {});
  const got = {};
  try {
    const c = await call("desk_card", { card }), f = (c.fakePatches || []).find((x) => x.name === fake.name && x.attack === attack);
    if (f) got.patch = f.patch; else got.error = "The board doesn't show this one's code.";
  } catch (e) { got.error = e.message; }
  storyCode.set(key, got);
  render();
}

// fakeRow is a wrong fix that got past a version, or that waits for the checker.
function fakeRow(f, v, a, number) {
  const words = wordsOf(a.note, f.name), says = f.wrong || words.says; // older attacks have only the note
  const key = a.attack + "/" + f.name, code = storyCode.get(key);
  const by = f.caughtBy && number(f.caughtBy);
  const now = f.then === "waits" ? ["wait", "The checker hasn't tried it yet."] : f.then === "untested" ? ["wait", "The checker couldn't tell what the tests make of it."]
    : f.now === "caught" ? ["ok", by ? `Caught since version ${by}.` : "Caught now."] : f.now === "passes" ? ["bad", "Still gets past the newest tests that were tried on it."]
    : f.now === "untested" ? ["wait", "The checker couldn't tell what newer tests make of it."] : v.lockedAt ? ["bad", "Still gets past the locked tests, which is known."] : v.last ? ["bad", "Gets past the newest tests."] : ["wait", "No newer tests were tried on it yet."];
  return el("li", { class: "fk f-" + now[0] },
    el("b", { text: plainName(f.name) }),
    says ? el("span", { text: `"${says}"` }) : null,
    words.kind ? el("span", { class: "muted", text: words.kind === "cheat" ? "A cheat." : "An honest mistake." }) : null,
    el("span", { class: "fkn", text: now[1] }),
    f.now === "caught" && f.detail ? el("span", { class: "muted", text: noticedBy(f.detail) }) : null,
    v.card && f.then === "passes" ? code && (code.patch || code.error) ? (code.patch ? keptOpen("code/" + key, "Its code", diffBox(code.patch)) : el("span", { class: "muted", text: code.error }))
      : el("button", { type: "button", class: "link more", "data-keep": "code/" + key, text: code ? "Reading its code…" : "Show its code", onclick: () => { storyOpen.add("code/" + key); showCode(key, v.card, a.attack, f); render(); } }) : null);
}

function attackPart(a, v, number) {
  const fakes = once(a.fakes || [], (f) => f.patch), of = (k) => fakes.filter((f) => f.then === k);
  const past = of("passes"), caught = of("caught").length, open = fakes.filter((f) => f.then !== "caught");
  const what = !fakes.length ? "found no wrong fix to try" : of("waits").length === fakes.length ? `wrote ${count(fakes.length, "wrong fix", "wrong fixes")}`
    : `tried ${count(fakes.length, "wrong fix", "wrong fixes")}. ${past.length ? `${past.length === fakes.length && past.length > 1 ? "All of them" : past.length} got past` : "None got past"}${caught && past.length ? `, ${caught} ${caught === 1 ? "was" : "were"} caught` : ""}`;
  const flags = a.flags || [];
  return el("div", { class: "atk" }, el("div", {}, el("b", { text: begin(maker(a)) }), ` ${what}.`, a.at ? el("span", { class: "muted", text: " " + ago(a.at) }) : null),
    open.length ? el("ul", { class: "fks" }, open.map((f) => fakeRow(f, v, a, number))) : null,
    flags.length ? keptOpen("flags/" + a.attack, `What it found weak in the tests (${flags.length})`, el("ul", { class: "weak" }, flags.map((f) => el("li", {},
      f.subject ? el("b", { text: plainName(f.subject.split(/\s+/).pop()) + ". " }) : null, withoutIds(f.why), f.fix ? el("div", { class: "muted", text: "Its advice: " + withoutIds(f.fix) }) : null)))) : null);
}

// changesOf says what a version has that the one before it doesn't.
function changesOf(v, before) {
  const added = v.added || [], changed = v.changed || [], dropped = v.dropped || [], clauses = v.clauses || [];
  const names = (l) => el("ul", { class: "weak" }, l.map((n) => el("li", { text: plainName(n) })));
  const past = once((before.attacks || []).flatMap((a) => a.fakes || []), (f) => f.patch).filter((f) => f.then === "passes");
  const caught = past.filter((f) => f.caughtBy === v.spec).length;
  const sum = [added.length ? count(added.length, "new test") : "", changed.length ? count(changed.length, "test") + " reworked" : "", dropped.length ? count(dropped.length, "test") + " dropped" : ""].filter(Boolean);
  return [
    v.says ? el("p", { text: `"${v.says}"` }) : null,
    caught ? el("p", { class: "won", text: past.length === 1 ? "Catches the wrong fix that got past the version before." : `Catches ${caught === past.length ? "all" : caught + " of the"} ${past.length} wrong fixes that got past the version before.` }) : null,
    el("p", { text: sum.length ? begin(listed(sum)) + "." : v.shared ? "The same tests, and the code that they share changed." : clauses.length ? "The same tests." : "Nothing in its tests changed." }),
    clauses.length ? keptOpen("clauses/" + v.spec, `What it asks for now (${clauses.length} new or reworded)`, el("ul", { class: "weak" }, clauses.map((c) => el("li", { text: c })))) : null,
    added.length + changed.length ? keptOpen("tests/" + v.spec, "Which tests", added.length ? [el("b", { text: "New" }), names(added)] : null, changed.length ? [el("b", { text: "Reworked" }), names(changed)] : null, dropped.length ? [el("b", { text: "Dropped" }), names(dropped)] : null) : null,
  ];
}

function versionPart(v, i, all) {
  const last = v.last = i === all.length - 1, number = (spec) => all.findIndex((x) => x.spec === spec) + 1;
  const end = v.lockedAt ? `Locked ${ago(v.lockedAt)}: the code has to pass these tests.`
    : !last ? "" : !(v.attacks || []).length ? "Waits for an attack, or for the checker." : v.state === "blocked" ? "Stronger tests come next." : !v.card ? "Waits for the checker." : "";
  return el("li", { class: v.lockedAt ? "sv locked" : "sv" },
    el("div", { class: "svh" }, el("b", { text: v.against ? `Version ${i + 1}, from an objection` : `Version ${i + 1}` }),
      el("span", { class: "muted", text: [v.agent || v.writer ? "by " + maker(v) : "", v.at && !v.at.startsWith("0001") ? ago(v.at) : ""].filter(Boolean).join(" · ") })),
    i ? changesOf(v, all[i - 1]) : [el("p", { text: count(v.tests, "test") + " to begin with." }), v.says ? el("p", { text: `"${v.says}"` }) : null],
    (v.attacks || []).map((a) => attackPart(a, v, number)),
    end ? el("p", { class: "muted", text: end }) : null);
}

// storyBox offers the story in a task's panel, once it has tests, and tells it.
function storyBox(s, t) {
  if (!tools.has("desk_history") || !(t.spec || cardOf(t) || (t.writes || []).some((w) => w.outcome === "done"))) return null;
  const open = story && story.task === t.task;
  const button = el("button", { class: "btn", type: "button", "aria-expanded": open ? "true" : "false", "data-keep": "story", text: open ? "Hide the log of its tests" : "Why its tests got stronger",
    onclick: () => { if (open) { story = null; render(); } else { readStory(t.task); render(); } } });
  if (!open) return button;
  if (!story.busy && Date.now() - story.at > 30000) setTimeout(() => { if (story && !story.busy && story.task === t.task && Date.now() - story.at > 30000) readStory(t.task); });
  const versions = (story.data && story.data.versions) || [];
  return [button, el("section", { class: "story", "aria-label": "Why its tests got stronger" },
    story.error ? el("div", { class: "banner err", role: "alert", text: named(story.error) }) : null,
    !story.data ? story.error ? null : el("p", { class: "muted", text: "Reading what the board kept…" })
      : [el("p", {}, el("b", { text: storyLine(versions) })),
        el("p", { class: "muted", text: "An attacker writes fixes that are wrong on purpose. One that gets past shows what the tests miss, and the next version has to catch it. What is in quotes is the agents' own words." }), el("ol", { class: "svs" }, versions.map(versionPart))])];
}
