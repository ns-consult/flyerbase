// The progress page: how far a problem is, when the rest should be done, where the
// time goes and what came back, for someone who steers the work and doesn't do it. It
// reads desk_status, and desk_history for what only an item's tests can tell
// (docs/problems.md, "The progress page"). What it counts is in numbers.js, and the
// owner's view of the people is in people.js.
"use strict";

let problems = [], problem = "", got = null; // desk_status' answer
let live = false, stopFeed = null, following = "", heardFeed = "", lastRead = 0;
// Each item's desk_history, by its task, with what the item was when it was read.
let histories = new Map(), historyMissed = false;
let view = ""; // "people" for the owner's look at who works on it
const HISTORIES = 60; // the newest items are enough to say what is usual

const owns = () => (problems.find((p) => p.id === problem) || {}).owns === true;
const count = (n, one, many) => n === 1 ? `one ${one}` : `${n} ${many || one + "s"}`;
const sentence = (text) => text[0].toUpperCase() + text.slice(1);
const tokens = (n) => n >= 1e6 ? (n / 1e6).toFixed(1) + "M" : n >= 1e3 ? Math.round(n / 1e3) + "k" : String(n || 0);
const lasted = (ms) => ms < HOUR ? Math.max(1, Math.round(ms / 60000)) + "\u00a0min" : ms < 48 * HOUR ? (ms / HOUR).toFixed(1) + "\u00a0h" : (ms / HOUR / 24).toFixed(1) + "\u00a0days";
const day = (at) => new Date(at).toLocaleDateString([], { month: "short", day: "numeric" });
const clockAt = (at) => new Date(at).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
const when = (at) => (day(at) === day(Date.now()) ? "" : day(at) + ", ") + clockAt(at);

const numRow = (label, value, dot) => el("div", { class: "num" }, dot ? el("i", { class: "g-" + dot, "aria-hidden": "true" }) : null, el("span", {}, label), el("b", { text: value }));
const small = (text) => el("p", { class: "small", text });
const pcard = (title, ...kids) => el("section", { class: "card" }, el("h2", { text: title }), ...kids);
const versionsOf = (t) => (histories.get(t.task) || {}).versions;
const readAll = () => wantsHistory().every((t) => histories.has(t.task));

// doneText says when the rest should be finished.
function doneText(s) {
  const f = s.forecast || {}, left = items(s).filter((t) => !finished(s, t)).length;
  if (!left) return "Every item is finished.";
  if (!f.finishHigh || time(f.finishHigh) < Date.now()) return `${sentence(count(left, "item"))} ${left === 1 ? "is" : "are"} left. There is no forecast for ${left === 1 ? "it" : "them"} yet.`;
  const last = left === 1 ? "The last item" : `The last ${left}`;
  return time(f.finishLow) > Date.now() ? `${last} should finish between ${when(f.finishLow)} and ${when(f.finishHigh)}.` : `${last} should finish by ${when(f.finishHigh)}.`;
}

function standingCard(s) {
  const list = items(s), at = stages.map(([k, label]) => [k, k === "beta" && s.branch ? `On ${s.branch}, waiting for a release` : s.untested && k === "ahead" ? "Waiting for an agent" : s.untested && !s.branch && k === "released" ? doneWord(s) : label, list.filter((t) => stageOf(s, t) === k).length]).filter((x) => x[2]);
  const bar = el("div", { class: "stagebar", role: "img", "aria-label": at.map(([, label, n]) => `${label}: ${n}`).join(", ") }, at.map(([k, , n]) => { const e = el("div", { class: "g-" + k }); e.style.flex = n; return e; }));
  return pcard(`Where the ${count(list.length, "item")} ${list.length === 1 ? "is" : "are"}`, bar, at.map(([k, label, n]) => numRow(label, n, k)),
    numRow("Stuck until a person helps", s.needYou || 0), el("p", { text: doneText(s) }));
}

// epicsCard says how far each of the problem's epics is, where its owner has any.
function epicsCard(s) {
  if (!(s.epics || []).length) return null;
  const row = (label, list) => {
    const n = list.filter((t) => finished(s, t)).length, fill = el("div", {});
    fill.style.width = (list.length ? (100 * n) / list.length : 0) + "%";
    return el("div", { class: "took epic" }, numRow(label, `${n} of ${list.length}`), fill);
  };
  const names = new Set(s.epics.map((e) => e.name)), rest = items(s).filter((t) => !names.has(t.epic));
  return pcard("Epics", s.epics.map((e) => row(e.title, items(s).filter((t) => t.epic === e.name))), rest.length ? row("In no epic", rest) : null, small("Finished items of all there are in each."));
}

function releaseCard(s) {
  const list = items(s).filter((t) => stageOf(s, t) === "beta"), since = Math.min(...list.map((t) => time(t.doneAt)).filter(Boolean));
  if (!list.length) return null;
  return pcard(owns() ? "Waiting for you" : "Waiting for the owner",
    el("p", { text: `${sentence(count(list.length, "finished item"))} ${list.length === 1 ? "waits" : "wait"} for a release.` + (isFinite(since) ? ` The oldest has waited ${lasted(Date.now() - since)}.` : "") }),
    el("a", { class: "btn" + (owns() ? " pri" : ""), href: "../release/?" + new URLSearchParams({ problem }), text: "See what is ready" }));
}

// burnCard draws what was finished and what was released over time, up to all there is.
const SVG = "http://www.w3.org/2000/svg";
function draws(tag, attrs, ...kids) {
  const e = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  e.append(...kids);
  return e;
}
function burnCard(s) {
  const list = items(s), done = list.filter((t) => finished(s, t) && t.doneAt).map((t) => time(t.doneAt)).sort((a, b) => a - b);
  const out = list.map((t) => outAt(s, t)).filter(Boolean).sort((a, b) => a - b);
  if (done.length < 2) return null;
  const now = Date.now(), f = s.forecast || {}, ends = done.length < list.length && time(f.finishHigh) > now ? time(f.finishHigh) : 0;
  const from = done[0] - (now - done[0]) * 0.05, to = Math.max(now, Math.min(ends, now + (now - from) * 0.4));
  const W = 326, H = 210, x0 = 24, x1 = W - 32, y0 = H - 26, y1 = 14, n = list.length;
  const x = (t) => (x0 + ((t - from) / (to - from)) * (x1 - x0)).toFixed(1), y = (k) => (y0 - (k / n) * (y0 - y1)).toFixed(1);
  const line = (l, cls) => draws("path", { class: cls, d: `M${x(from)} ${y(0)}` + l.map((t, i) => `H${x(t)}V${y(i + 1)}`).join("") + `H${x(now)}` });
  const end = (k, cls, dy) => [draws("circle", { class: cls, cx: x(now), cy: y(k), r: 4.5 }), draws("text", { class: "end", x: +x(now) + 9, y: +y(k) + dy }, String(k))];
  const half = Math.round(n / 2), near = Math.abs(y(done.length) - y(out.length)) < 14;
  const marks = [0, ...(n > 3 ? [half] : []), n].flatMap((k) => [draws("line", { class: k === n ? "goal" : "", x1: x0, x2: x1, y1: y(k), y2: y(k) }), draws("text", { x: x0 - 6, y: +y(k) + 4, "text-anchor": "end" }, String(k))]);
  const days = [[from, "start"], [now, "middle"]].map(([t, anchor]) => draws("text", { x: x(t), y: H - 6, "text-anchor": anchor }, t === now ? "now" : day(done[0])));
  const words = `${done.length} of ${n} finished` + (s.branch ? `, ${out.length} released` : "");
  return pcard(s.branch ? "Finished work, and work people can use" : "Finished work",
    el("div", { class: "key" }, el("span", {}, el("i", { class: "finished" }), "Finished"), s.branch ? el("span", {}, el("i", { class: "out" }), "Released") : null, el("span", { text: `${n} in all` })),
    draws("svg", { class: "burn", viewBox: `0 0 ${W} ${H}`, role: "img", "aria-label": words }, ...marks, ...days,
      ...(ends ? [draws("rect", { class: "soon", x: x(Math.min(to, Math.max(now, time(f.finishLow)))), y: +y(n) - 5, width: Math.max(4, x(to) - x(Math.min(to, Math.max(now, time(f.finishLow))))), height: 10, rx: 4 })] : []),
      line(done, "finished"), ...end(done.length, "finished", near ? 0 : 4), ...(s.branch && done.length !== out.length ? [line(out, "out"), ...end(out.length, "out", near ? 12 : 4)] : s.branch ? [line(out, "out")] : [])),
    small([s.branch ? "The gap between the lines is finished work that waits for a release." : "", ends ? "The pale bar at the top is when the rest should finish." : ""].filter(Boolean).join(" ")),
    el("details", { "data-keep": "burn-list" }, el("summary", { text: "Every finished item" }), list.filter((t) => finished(s, t) && t.doneAt).sort((a, b) => time(b.doneAt) - time(a.doneAt)).map((t) =>
      numRow(el("a", { href: "../problems/?" + new URLSearchParams({ problem, task: t.task }), text: t.title || t.task }), `${day(t.doneAt)}, ${clockAt(t.doneAt)}`))));
}

const steps = [["tests", "Writing and attacking the tests"], ["code", "Writing the code"], ["check", "Checking it"], ["wait", "Waiting for a release"]];
function stepsCard(s) {
  const spans = wantsHistory().filter((t) => versionsOf(t)).map((t) => spansOf(s, t, versionsOf(t)));
  const list = steps.map(([k, label]) => ({ k, label, ms: median(spans.map((x) => x[k])) })).filter((x) => x.ms != null);
  if (list.length < 2) return null;
  const top = Math.max(...list.map((x) => x.ms)), most = list.find((x) => x.ms === top);
  const name = { tests: "Writing and attacking tests takes", code: "Writing the code takes", check: "Checking takes", wait: "Waiting for a release takes" }[most.k];
  return pcard(name + " the longest", list.map((x) => {
    const bar = el("div", {}); bar.style.width = (100 * x.ms) / top + "%";
    return el("div", { class: "took" + (x === most ? " most" : "") }, numRow(x.label, lasted(x.ms)), bar);
  }), small("For the item in the middle: half took less, half took more. Each step counts only the items that are through it."));
}

function paceCard(s) {
  const rows = releasesOf(s).map((r) => ({ ...r, ms: median(r.tasks.map((t) => spansOf(s, t, versionsOf(t)).all)) })).filter((r) => r.ms != null).slice(-6);
  if (rows.length < 2) return null;
  const open = items(s).some((t) => !finished(s, t));
  return pcard("From start to finished", rows.map((r) => numRow(`${r.at ? "Released " + day(r.at) : "Not released yet"} (${count(r.tasks.length, "item")})`, lasted(r.ms))),
    small("For the item in the middle, without the wait for a release." + (open ? " Slow items finish last, so the newest figure can still rise." : "")));
}

function qualityCard(s) {
  if (s.untested) return null;
  const all = handIns(s), back = all.filter(backOf), failed = all.filter((a) => a.verdict && a.verdict !== "pass"), w = wrongFixes([...histories.values()]);
  if (!all.length) return null;
  return pcard("Quality", numRow("Changes handed in", all.length), numRow("Failed their check", failed.length), numRow("Sent back after they passed", back.length),
    w.tried ? el("p", { text: `Agents tried ${count(w.tried, "deliberately wrong fix", "deliberately wrong fixes")} to see whether the tests notice, and ${w.past} got past the tests of the time.` + (w.past ? ` Stronger tests now catch ${w.caught} of those.` : "") + " One that gets past isn't a fault in a change: it means that no test would notice it." }) : null, faultsRow(s));
}

function costCard(s) {
  if (!s.tokens && !s.budget && !s.untold) return null;
  return pcard("Cost", numRow("Tokens counted", tokens(s.tokens)), s.budget ? numRow("Of the budget", `${tokens(s.budgetSpent != null ? s.budgetSpent : s.tokens)} of ${tokens(s.budget)}`) : null,
    s.untold ? small(`${sentence(count(s.untold, "piece"))} of work didn't say what ${s.untold === 1 ? "it" : "they"} took, so the true figure is higher.`) : null);
}

function headline(s) {
  const list = items(s), done = list.filter((t) => finished(s, t)).length, out = list.filter((t) => stageOf(s, t) === "released").length;
  if (!list.length) return "Nothing is on this board yet";
  return `${done} of ${list.length} items ${done === 1 ? "is" : "are"} finished` + (s.branch ? `, and ${out} ${out === 1 ? "is" : "are"} released` : "");
}

function progressView(s) {
  return [el("h1", { text: headline(s) }),
    !readAll() ? el("p", { class: "muted", role: "status", text: "Reading what happened to each item…" }) : historyMissed ? el("p", { class: "muted", text: "Some items' history couldn't be read, so a few numbers leave them out." }) : null,
    el("div", { class: "pcards" }, ...[standingCard(s), releaseCard(s), newsCard(s), daysCard(s), burnCard(s), epicsCard(s), readAll() ? [stepsCard(s), paceCard(s), qualityCard(s)] : null, costCard(s)].flat())];
}

function render() { redraw(draw); }

function draw() {
  renderWho();
  const q = problem ? "?problem=" + encodeURIComponent(problem) : "";
  for (const [id, to] of [["tomap", "problems"], ["tolocks", "locks"], ["torelease", "release"]]) tab(id).href = `../${to}/${q}`;
  const open = new Set([...document.querySelectorAll("details[open]")].map((d) => d.dataset.keep));
  const pick = problems.length > 1 ? el("select", { "aria-label": "Problem", onchange: (e) => { problem = e.target.value; history.replaceState(null, "", "?problem=" + encodeURIComponent(problem)); readAddress(); got = null; histories = new Map(); load().then(() => { render(); followFeed(); }); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  document.getElementById("main").replaceChildren(...[
    el("div", {}, el("span", { class: "muted", text: (problems.find((p) => p.id === problem) || {}).title || problem }), " ", pick),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Its progress shows here") : null,
    got ? [viewTabs(), ...(view === "people" && owns() ? peopleView(got) : progressView(got))] : null,
  ].flat(3).filter((x) => x != null && x !== false));
  for (const d of document.querySelectorAll("details")) d.open = open.has(d.dataset.keep);
}

// wantsHistory is the items whose history says something: the newest that somebody
// began, by when they were finished.
function wantsHistory() {
  if (!got || got.untested || !tools.has("desk_history")) return [];
  const last = (t) => time(t.doneAt) || Infinity;
  return items(got).filter((t) => t.spec || t.doneAt || (t.writes || []).length || (t.attempts || []).length).sort((a, b) => last(b) - last(a)).slice(0, HISTORIES);
}

// readHistories reads the history of each item that is new or moved since, a few at a time.
let readingHistories = false;
async function readHistories() {
  if (readingHistories) return;
  readingHistories = true;
  const asked = problem, was = (t) => JSON.stringify([t.state, t.spec, (t.writes || []).length, (t.attempts || []).length]);
  const todo = wantsHistory().filter((t) => (histories.get(t.task) || {}).was !== was(t));
  const missed = [];
  await Promise.all([1, 2].map(async () => {
    for (let t = todo.shift(); t && asked === problem; t = todo.shift()) {
      let versions = (histories.get(t.task) || {}).versions;
      try { versions = (await call("desk_history", { problem: asked, task: t.task })).versions || []; } catch { missed.push(t.task); }
      if (asked === problem) histories.set(t.task, { was: was(t), versions });
    }
  }));
  readingHistories = false;
  if (asked !== problem) { readHistories(); return; }
  historyMissed = missed.length > 0;
  render();
}

async function load() {
  try {
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem) { error = ""; return; }
    const asked = problem, r = await call("desk_status", { problem });
    if (asked !== problem) return; // another was picked meanwhile
    got = r; error = ""; lastRead = Date.now();
    readHistories();
    readChanges().then(render);
  } catch (e) { error = e.message; }
}

let reading = false, again = false;
async function reread() {
  if (reading) { again = true; return; }
  reading = true;
  do { again = false; await load(); render(); } while (again);
  reading = false;
}

// onFeed reads the status again when a task or the branch moved.
function onFeed(f) {
  const now = JSON.stringify([f.tasks, f.branch]);
  if (heardFeed && now !== heardFeed) { reread(); setTimeout(reread, 4000); } // what the desk reads can trail the feed
  heardFeed = now;
}

function followFeed() {
  const want = document.visibilityState === "visible" ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want; live = false; heardFeed = "";
  if (want) stopFeed = follow("v1/listen?" + new URLSearchParams({ doc: "feeds/" + want }), onFeed, (on) => { live = !!on; });
}

page.signedIn = () => "Signed in.";

addEventListener("DOMContentLoaded", async () => {
  page.start = async () => { problems = []; problem = ""; got = null; histories = new Map(); error = ""; await load(); render(); followFeed(); };
  readAddress();
  await loadConfig();
  await page.start();
  setInterval(() => { if (document.visibilityState === "visible" && Date.now() - lastRead > (live ? 60000 : 15000)) reread(); }, 5000);
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") reread(); followFeed(); });
});
