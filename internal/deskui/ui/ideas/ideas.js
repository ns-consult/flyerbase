// The ideas page: what people would like a problem to do, before anybody made an item of
// it (docs/problems.md, "Ideas"). Anyone who signs in may have one, in their own words, and
// needs no agent for it. This file has the list and what the page keeps; idea.js shows one.
// Every value from the desk is set with textContent.
"use strict";

let problems = [], problem = "", got = null, onBoard = new Map(), lastRead = 0;
let open = "", filter = "all"; // the idea that is shown, by its id
let mine = "", posted = "", busy = "", refused = null; // refused: {at, text} of the last thing that went wrong
let stopFeed = null, following = "";

const FILTERS = [["all", "All"], ["open", "Taking shape"], ["added", "On the roadmap"], ["declined", "Not now"]];
const ideas = () => (got && got.ideas) || [];
const lastDraft = (i) => (i.says || []).filter((s) => s.draft).pop();
const backed = (i) => i.backers.includes(viewer());

// titleOf is what an idea goes by: its newest draft's title, else how its words begin.
function titleOf(i) {
  const d = lastDraft(i);
  if (d) return d.draft.title;
  const line = i.text.split("\n")[0];
  return line.length > 80 ? line.slice(0, 77).trimEnd() + "…" : line;
}

// stateOf says where an idea stands: its chip's words and color.
function stateOf(i) {
  if (i.state === "waiting") return ["Waits to be let in", "is-waits"];
  if (i.state === "declined") return ["Not now", ""];
  if (i.state === "added") {
    const t = onBoard.get(i.task) || {};
    if (t.released) return ["Released", "is-done"];
    if (t.state === "merged") return [got && branch ? "On beta" : "Done", "is-done"];
    return t.state === "closed" ? ["Taken off the roadmap", ""] : ["On the roadmap", "is-added"];
  }
  if (i.drafting) return ["Being drafted", "is-waits"];
  return lastDraft(i) ? ["Taking shape", "is-open"] : ["Waits for an agent", "is-waits"];
}
let branch = "";

const chipOf = (i) => { const [text, cls] = stateOf(i); return el("span", { class: "chip " + cls, text }); };

// want is how many people want an idea, whoever had it among them.
const want = (i) => { const n = i.backers.length; return n ? `${n + 1} want this` : "1 wants this"; };

function backButton(i) {
  if (!got.canPost || i.by === viewer() || i.state !== "open") return el("span", { class: "muted", text: want(i) });
  const on = backed(i);
  return el("button", { class: "btn", type: "button", "aria-pressed": String(on), "data-keep": "back-" + i.id, disabled: busy === "back-" + i.id,
    text: on ? `You want this too (${i.backers.length + 1})` : `I want this too (${i.backers.length + 1})`,
    onclick: () => act("back-" + i.id, "desk_idea_back", { idea: i.id, off: on }) });
}

// act calls a tool about an idea, and puts the answer in place of what the page had. It
// says whether that went well.
async function act(at, tool, args) {
  if (busy) return false;
  busy = at; refused = null; render();
  try {
    const i = await call(tool, { problem, ...args });
    const all = ideas(), n = all.findIndex((x) => x.id === i.id);
    if (n < 0) all.unshift(i); else all[n] = i;
    busy = "";
    reread();
    return i;
  } catch (e) { refused = { at, text: e.message }; }
  busy = ""; render();
  return false;
}
const refusal = (at) => refused && refused.at === at ? el("p", { class: "jerror", role: "alert", text: named(refused.text) }) : null;

// field is a box to write in that keeps its words while the page draws itself again. set
// gets them, and send is the button that needs some.
function field(tag, attrs, value, set, send) {
  const box = el(tag, { ...attrs, oninput: () => { set(box.value); if (send) send.disabled = !!busy || !box.value.trim(); } });
  box.value = value;
  if (send) send.disabled = !!busy || !value.trim();
  return box;
}

function postBox() {
  if (!got) return null;
  if (!got.canPost) {
    return el("div", { class: "banner info" }, el("b", { text: "Have an idea?" }), " Sign in and say it in a sentence. You need no agent, and you don't have to be on the board.");
  }
  const go = el("button", { class: "btn pri", type: "submit", text: busy === "post" ? "Sharing…" : "Share it" });
  return el("form", { class: "card ideabox", onsubmit: async (e) => {
      e.preventDefault();
      const i = mine.trim() && await act("post", "desk_idea", { text: mine.trim() });
      if (i) { mine = ""; posted = i.id; filter = "all"; render(); }
    } },
    el("label", { for: "thought", text: "Share an idea" }),
    field("textarea", { id: "thought", rows: 2, maxlength: 1000, "data-keep": "thought", placeholder: "What do people keep asking for?" }, mine, (v) => { mine = v; }, go),
    el("div", { class: "cardhead" }, el("span", { class: "muted", text: (got.visibility === "public" ? "Anyone can read it." : "Everyone on this board can read it.") + (got.new ? " Your first one shows once somebody who runs this board lets it in." : "") }), go),
    refusal("post"));
}

function postedBox() {
  const i = ideas().find((x) => x.id === posted);
  if (!i) return null;
  return el("div", { class: "banner ok", role: "status", text: i.state === "waiting" ? "Thanks. It shows to everyone once somebody who runs this board lets it in."
    : "Shared. The next agent that has time writes a draft of it, which can take a while. Come back to shape it." });
}

// waitingBox are the first ideas of people who are new here, for whoever decides.
function waitingBox() {
  const list = got && got.canDecide ? ideas().filter((i) => i.state === "waiting") : [];
  if (!list.length) return null;
  return el("section", { class: "card" }, el("h2", { text: "Waiting for you" }),
    el("p", { class: "muted", text: "These people are new here. If you let one in, their next ideas show by themselves, and agents read what they write." }),
    list.map((i) => el("div", { class: "asks" }, el("span", {}, el("b", { text: begin(personName(i.by)) }), ` wrote ${ago(i.at)}: `, el("span", { class: "words", text: i.text })),
      el("div", { class: "chips" },
        el("button", { class: "btn pri", type: "button", "data-keep": "in-" + i.id, disabled: !!busy, text: "Let it in", onclick: () => act("in-" + i.id, "desk_idea_decide", { idea: i.id, decision: "show" }) }),
        el("a", { class: "btn", href: href(i.id), onclick: (e) => go(e, i.id), text: "Look at it" })),
      refusal("in-" + i.id))));
}

const href = (id) => "?" + new URLSearchParams({ problem, ...(id ? { idea: id } : {}) });
function go(e, id) {
  if (e.metaKey || e.ctrlKey || e.shiftKey || e.button) return; // in a tab of its own
  e.preventDefault();
  open = id; refused = null; history.pushState(null, "", href(id)); render(); scrollTo(0, 0);
}

function ideaRow(i) {
  const said = i.by === viewer() ? "You wrote" : begin(personName(i.by)) + " wrote", title = titleOf(i);
  return el("article", { class: "card idearow" },
    el("div", { class: "grow1" }, el("a", { class: "name", href: href(i.id), onclick: (e) => go(e, i.id), text: title }),
      el("span", { class: "muted" }, `${said} ${ago(i.at)}` + (lastDraft(i) ? ": " : ""), lastDraft(i) ? el("span", { class: "words", text: i.text }) : null)),
    chipOf(i), backButton(i), refusal("back-" + i.id));
}

// Those that take shape come first where more people want them.
function listBox() {
  const all = ideas().filter((i) => i.state !== "waiting" || i.by === viewer());
  const shown = all.filter((i) => filter === "all" || i.state === filter || filter === "open" && i.state === "waiting");
  const rank = (i) => ["open", "waiting"].includes(i.state) ? 0 : i.state === "added" ? 1 : 2;
  shown.sort((a, b) => rank(a) - rank(b) || (b.id === posted) - (a.id === posted) || b.backers.length - a.backers.length || new Date(b.at) - new Date(a.at));
  return el("section", { class: "sayings" },
    el("div", { class: "cardhead" }, el("h2", { text: "Ideas" }), el("div", { class: "filters" }, FILTERS.map(([id, label]) =>
      el("button", { class: "btn", type: "button", "aria-pressed": String(filter === id), text: label, onclick: () => { filter = id; render(); } })))),
    shown.length ? shown.map(ideaRow) : el("p", { class: "muted", text: all.length ? "None of these." : ideas().length ? "None shows yet." : got.canPost ? "Nobody has shared one yet. Yours can be the first." : "Nobody has shared one yet." }));
}

function render() { redraw(draw); }

function draw() {
  renderWho();
  const q = problem ? "?problem=" + encodeURIComponent(problem) : "";
  for (const [id, to] of [["tomap", "problems"], ["toprogress", "progress"], ["tolocks", "locks"], ["torelease", "release"]]) document.getElementById(id).href = `../${to}/${q}`;
  const i = open && ideas().find((x) => x.id === open);
  document.title = i ? titleOf(i) : "Ideas";
  const pick = problems.length > 1 && !open ? el("select", { "aria-label": "Problem", onchange: async (e) => {
    problem = e.target.value; got = null; onBoard = new Map(); posted = ""; history.replaceState(null, "", href()); await load(); render(); followFeed(); } },
    problems.map((p) => el("option", { value: p.id, selected: p.id === problem, text: p.title || p.id }))) : null;
  const top = open ? el("div", {}, el("a", { class: "btn", href: href(), onclick: (e) => go(e, ""), text: "All ideas" }))
    : el("div", { class: "sayings" }, pick ? el("div", {}, pick) : null, el("h1", { text: "What should we build next?" }),
      el("p", { class: "intro", text: "A rough thought is enough. An agent writes a draft of it, and you shape that together. Nobody builds it until a product owner puts it on the roadmap." }));
  document.getElementById("main").replaceChildren(...[top,
    error ? el("div", { class: "banner err", role: "alert", text: error }) : null,
    !problem && !error ? noProblem("Its ideas show here") : null,
    ...(!got ? [] : !open ? [postBox(), postedBox(), waitingBox(), listBox()] : i ? ideaBox(i) : [el("p", { class: "muted", text: "There is no such idea here, or it waits to be let in." })]),
  ].flat().filter((x) => x != null && x !== false));
}

async function load() {
  try {
    if (!problem) ({ problems, problem } = await problemList());
    if (!problem) { error = ""; return; }
    if (!tools.has("desk_ideas")) { error = "This desk has no ideas yet. Its next version does."; return; }
    const asked = problem, r = await call("desk_ideas", { problem });
    if (asked !== problem) return; // another was picked meanwhile
    got = r; error = ""; lastRead = Date.now();
    // The whole board only where an idea is on it, or names an item of it.
    if (ideas().some((i) => i.task || (i.says || []).some((s) => s.draft && (s.draft.overlaps || []).length))) {
      const s = await call("desk_status", { problem }).catch(() => null);
      if (s && asked === problem) { onBoard = new Map(s.tasks.map((t) => [t.task, t])); branch = s.branch || ""; }
    }
  } catch (e) { error = e.message; }
}

let reading = false, again = false;
async function reread() {
  if (reading) { again = true; return; }
  reading = true;
  do { again = false; await load(); render(); } while (again);
  reading = false;
}

// The feed tells of the board, and with it of an agent that took an idea or drafted it.
function followFeed() {
  const want = document.visibilityState === "visible" && got ? problem : "";
  if (want === following) return;
  if (stopFeed) stopFeed();
  stopFeed = null; following = want;
  let heard = "";
  if (want) stopFeed = follow("v1/listen?" + new URLSearchParams({ doc: "feeds/" + want }), (f) => {
    const now = JSON.stringify([f.tasks, f.agents]);
    if (heard && heard !== now) reread();
    heard = now;
  }, () => {});
}

page.signedIn = () => "Signed in.";
// Not while somebody writes: a redraw keeps their words, but moves what they look at.
page.typing = () => { const a = document.activeElement; return !!a && a.matches("textarea, input") && !!a.value; };

addEventListener("DOMContentLoaded", async () => {
  const readAddress = () => { open = new URLSearchParams(location.search).get("idea") || ""; };
  page.start = async () => { problems = []; problem = ""; got = null; posted = ""; error = ""; await load(); render(); followFeed(); };
  readAddress();
  addEventListener("popstate", () => { readAddress(); render(); });
  await loadConfig();
  await page.start();
  setInterval(() => { if (document.visibilityState === "visible" && !page.typing() && Date.now() - lastRead > 15000) reread(); }, 5000);
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") reread(); followFeed(); });
});
