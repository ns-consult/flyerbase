// What is new on a problem's branch (docs/problems.md, "A demo when an item reaches the
// branch"): one change after the other, played as somebody would meet it, and the word of
// whoever is behind it, "yes, that's it" or "not quite". Reads desk_changes and answers
// with desk_demo_answer. Uses newPlayer from player.js.
"use strict";

let problems = [], problem = "", got = null; // desk_changes' answer
let list = [], at = "", player = null, playing = ""; // hand-ins in the order they are shown, the one shown or "end", and its player
let live = false, stopFeed = null, following = "", heardFeed = "", lastRead = 0;
const kept = new Map(); // hand-in → its change as it was read last: one that is sent back is gone from the desk's list
const said = new Map(); // hand-in → the answer given here
const drafts = new Map(); // hand-in → {open, text, follows, busy, error}

const branchName = () => got.branch || "the branch for finished work";
const answerOf = (h) => said.get(h) || (kept.get(h) || {}).answer;
const mayAnswer = () => !!got.canAnswer && tools.has("desk_demo_answer");
const titleOf = (c) => c.title || c.task;
const pageHref = (page, q, hash) => `../${page}/?` + new URLSearchParams({ problem, ...q }) + (hash || "");

function draftOf(h) {
  if (!drafts.has(h)) drafts.set(h, { open: false, text: "", follows: "", busy: false, error: "" });
  return drafts.get(h);
}

// gather puts what the desk lists now behind what is there already, so that nothing moves
// under the reader. What went out or came off meanwhile goes, unless it was answered here.
function gather() {
  const there = got.changes.filter((c) => !got.branch || c.onBranch);
  for (const c of there) kept.set(c.handin, c);
  const ids = there.map((c) => c.handin), first = !list.length;
  list = [...list.filter((h) => ids.includes(h) || said.has(h) || h === at), ...ids.filter((h) => !list.includes(h))];
  if (!first && at) return;
  const task = new URLSearchParams(location.search).get("task"), asked = there.find((c) => c.task === task);
  if (!asked) list.sort((x, y) => !!answerOf(x) - !!answerOf(y)); // those that wait for an answer first
  at = asked ? asked.handin : list[0] || "";
}

function go(h) {
  at = h;
  render();
  scrollTo({ top: 0 });
}

const after = (h) => list[list.indexOf(h) + 1] || "end";

async function send(c, d, fits) {
  d.busy = true; d.error = ""; render();
  try {
    const r = await call("desk_demo_answer", { problem, handin: c.handin, fits, ...(fits ? {} : { says: d.text.trim(), follows: d.follows }) });
    said.set(c.handin, r.answer);
    drafts.delete(c.handin);
    await load();
    if (at === c.handin) go(after(c.handin)); // unless the reader went on meanwhile
    return;
  } catch (e) { d.error = e.message; d.busy = false; }
  render();
}

// answerLine says what was answered, and what follows from it.
function answerLine(a) {
  if (a.fits) return `${begin(personName(a.by))} said yes, that's it, ${ago(a.at)}.`;
  const then = a.follows === "fix" ? "It goes back to the agents before a release has it." : a.item ? "It can go out as it is, and what is missing is an item of its own." : "The problem's owner says what follows from it.";
  return `${begin(personName(a.by))} said not quite, ${ago(a.at)}. ${then}`;
}

// notQuite asks what is missing, and what is to happen with the change.
function notQuite(c, d) {
  const send1 = el("button", { class: "btn pri", type: "button", "data-keep": "send", text: d.busy ? "Sending…" : "Send", onclick: () => send(c, d, false) });
  const ready = () => { send1.disabled = d.busy || !d.text.trim() || !d.follows; };
  const way = (follows, name, what) => el("button", { class: "way", type: "button", "data-keep": "way-" + follows, "aria-pressed": d.follows === follows ? "true" : "false", disabled: d.busy, onclick: () => { d.follows = follows; render(); } }, el("b", { text: name }), el("span", { text: what }));
  ready();
  return [el("div", { class: "notquite" },
    el("label", {}, el("b", { text: "What is missing, or not as you meant it?" }),
      el("textarea", { rows: 3, maxlength: 1000, "data-keep": "words", disabled: d.busy, placeholder: "It should also…", text: d.text, oninput: (e) => { d.text = e.target.value; ready(); } })),
    el("div", { class: "ways", role: "group", "aria-label": "What happens with it" },
      way("fix", "Fix it first", `It comes off ${branchName()} and stays out of the next release. Agents write its tests again with your words, and then make the change again. This can't be taken back.`),
      way("next", "Let it go out, and improve it next", "It stays as it is. What you wrote becomes a new item, and agents take that like any other.")),
    d.error ? el("div", { class: "banner err", role: "alert", text: d.error }) : null,
    el("p", { class: "muted", text: "Everyone who can read this problem reads what you write here." })),
    el("div", { class: "chips answerbar" }, send1, el("button", { class: "btn", type: "button", disabled: d.busy, text: "Cancel", onclick: () => { d.open = false; d.error = ""; render(); } }))];
}

// answerBox is what was answered, and what there is to answer with: a bar that stays at the
// bottom of the window, which only a child of main does.
function answerBox(c) {
  const a = answerOf(c.handin), d = draftOf(c.handin);
  const box = (...kids) => el("div", { class: "notquite" }, a ? el("div", { class: "banner " + (a.fits ? "ok" : "info") }, answerLine(a), a.says ? el("div", { class: "said", text: a.says }) : null) : null, ...kids);
  if (a && a.follows === "fix" || !kept.has(c.handin)) return box();
  if (!mayAnswer()) // the desk offers a guest no tool for it, so say who can
    return box(a ? null : el("p", { class: "muted", text: "Is it what you meant? The problem's owner answers here, once signed in." }));
  if (d.open) return [a ? box() : null, ...notQuite(c, d)];
  return [box(d.error ? el("div", { class: "banner err", role: "alert", text: d.error }) : null,
  el("p", { class: "muted", text: "A yes releases nothing by itself. You approve what goes out afterwards." })),
  el("div", { class: "answers answerbar" },
    el("button", { class: "btn pri", type: "button", "data-keep": "yes", disabled: d.busy || !!(a && a.fits), text: "Yes, that's it", onclick: () => send(c, d, true) }),
    el("button", { class: "btn", type: "button", "data-keep": "notquite", disabled: d.busy, text: "Not quite…", onclick: () => {
      d.open = true; render();
      const words = document.querySelector(".notquite textarea");
      if (words) words.focus();
    } }))];
}

// playerOf is the player of a change's demo, the same one for as long as it is shown.
function playerOf(c) {
  if (playing !== c.handin) {
    if (player) player.stop();
    playing = c.handin;
    player = c.demo && (c.demo.before || c.demo.after) ? newPlayer(c.demo) : null;
  }
  return player;
}

function demoCard(c) {
  const p = playerOf(c), i = list.indexOf(c.handin), d = c.demo || {};
  return [
    el("div", { class: "top" }, el("span", { class: "muted", text: `${i + 1} of ${list.length} on ${branchName()}` }),
      el("div", { class: "chips" },
        i > 0 ? el("button", { class: "btn", type: "button", "data-keep": "back", text: "‹ Back", onclick: () => go(list[i - 1]) }) : null,
        el("button", { class: "btn", type: "button", "data-keep": "next", text: answerOf(c.handin) || !mayAnswer() ? "Next ›" : "Skip ›", onclick: () => go(after(c.handin)) }))),
    el("section", { class: "card" },
      el("h2", { text: titleOf(c) }),
      c.says || c.objective ? el("p", { class: "says", text: c.says || c.objective }) : null,
      d.story ? el("p", { class: "problem", text: d.story.problem.join(" ") }) : null,
      d.watch && !d.story ? el("p", { class: "muted" }, el("b", { text: "Watch: " }), d.watch) : null,
      p ? p.node : el("p", { class: "muted", text: "It has no demo to play. This is what it makes true:" }),
      p ? null : el("ul", {}, (c.doneWhen || []).map((x) => el("li", { text: x }))),
      d.before && d.after && (d.before.printed || d.story) ? el("details", {}, el("summary", { text: d.story ? "All that it printed, before and now" : "Before and now, side by side" }), el("div", { class: "sides" }, shownSide("Before", d.before, d.after), shownSide("Now", d.after, d.before))) : null,
      c.wants ? el("details", {}, el("summary", { text: "What was asked for" }), el("div", { class: "words", text: c.wants })) : null),
    answerBox(c),
    el("div", { class: "links" }, el("a", { href: pageHref("release", {}, "#change-" + encodeURIComponent(c.task)), text: "How it was checked" })),
  ];
}

// theEnd sums up what was said, and leads to the approval: a yes to a demo isn't one.
function theEnd() {
  const with_ = (f) => list.filter((h) => f(answerOf(h))), yes = with_((a) => a && a.fits), not = with_((a) => a && !a.fits), open = with_((a) => !a);
  const row = (h) => el("li", {}, el("button", { class: "btn", type: "button", text: titleOf(kept.get(h)), onclick: () => go(h) }), answerOf(h) && answerOf(h).says ? el("div", { class: "muted", text: answerOf(h).says }) : null);
  const part = (name, hs) => hs.length ? el("section", { class: "card" }, el("h2", { text: name === "All" ? `All ${hs.length}` : `${name} (${hs.length})` }), el("ul", { class: "told-list" }, hs.map(row))) : null;
  const link = el("a", { class: "btn pri", href: pageHref("release", {}), text: "Go on to the release" });
  return [
    el("div", { class: "top" }, el("span", { class: "muted", text: "That was all of it" }), el("button", { class: "btn", type: "button", text: "‹ Back", onclick: () => go(list[list.length - 1]) })),
    part("Yes, that's it", yes), part("Not quite", not), part(mayAnswer() || yes.length || not.length ? "No answer yet" : "All", open),
    yes.length ? el("div", { class: "banner info", text: "Your yes hasn't released anything. The release page is where you approve what goes out." }) : null,
    el("div", {}, link),
  ];
}

function render() { redraw(draw); }

function draw() {
  renderWho();
  const q = problem ? "?problem=" + encodeURIComponent(problem) : "";
  for (const [id, to] of [["tomap", "problems"], ["toprogress", "progress"], ["tolocks", "locks"], ["torelease", "release"]]) document.getElementById(id).href = `../${to}/${q}`;
  const open = [...document.querySelectorAll("#main details")].map((x) => x.open), top = player ? player.node.querySelector("pre").scrollTop : 0;
  const c = kept.get(at), main = document.getElementById("main");
  if (!c && player) { player.stop(); player = null; playing = ""; }
  main.replaceChildren(...[
    el("h1", { text: "See what is new" }),
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Finished work shows here") : null,
    got && !list.length ? el("p", { class: "intro", text: `Nothing new is on ${branchName()} right now. Each change comes here once it passed its checks.` }) : null,
    got && list.length ? (c && at !== "end" ? demoCard(c) : theEnd()) : null,
  ].flat(3).filter((x) => x != null && x !== false));
  if (player) player.node.querySelector("pre").scrollTop = top; // a node that is put back starts at its top
  if (shownFor === at) main.querySelectorAll("details").forEach((x, i) => { x.open = !!open[i]; });
  shownFor = at;
}
let shownFor = "";

async function load() {
  try {
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem || !tools.has("desk_changes")) { error = ""; return; }
    got = await call("desk_changes", { problem });
    gather(); error = ""; lastRead = Date.now();
  } catch (e) { error = e.message; }
}

let reading = false, again = false;
async function reread() {
  if (reading) { again = true; return; }
  reading = true;
  const seen = () => JSON.stringify([{ ...got, at: "", readAt: "" }, error, problem]);
  do { again = false; const was = seen(); await load(); if (seen() !== was) render(); } while (again);
  reading = false;
}

// onFeed reads the changes again when a task or the branch moved.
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
  page.start = async () => { problem = ""; got = null; list = []; at = ""; kept.clear(); said.clear(); drafts.clear(); error = ""; await load(); render(); followFeed(); };
  await loadConfig();
  await page.start();
  setInterval(() => { if (document.visibilityState === "visible" && Date.now() - lastRead > (live ? 60000 : 15000)) reread(); }, 5000);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") reread(); else if (player) player.pause();
    followFeed();
  });
});
