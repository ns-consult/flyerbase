// Adding an item to a problem from the board: a title and what the person
// wants, in their own words. Agents write its tests and build it from there
// (docs/problems.md, "The problem page"). Only whoever the desk says may add
// sees the button.
// Uses ../shared/common.js, and status, problem, problems, picked, render and
// reload from problem.js.
"use strict";

// What the reader is adding: {title, wants, busy, error}, or null. It is kept
// while the page draws itself again.
let adding = null, added = null; // added: {title, had} of the last one

const nextUp = () => status && status.untested ? "The next agent that looks for work builds it." : "The next agent that looks for work writes its tests, and then agents build it.";

function mayAdd() {
  const p = problems.find((x) => x.id === problem) || {};
  return tools.has("desk_add") && !!(p.canAdd || (status && status.canAdd));
}

// mayOwn says whether the reader is one of the problem's owners. A product owner adds
// items too, and what else its owners do stays with them.
function mayOwn() {
  return !!(problems.find((x) => x.id === problem) || {}).owns;
}

function addButton() {
  if (adding || !mayAdd()) return null;
  return el("button", { class: "btn pri", type: "button", text: "Add an item", onclick: () => {
    adding = { title: "", wants: "", busy: false, error: "" }; added = null; render();
    const box = document.querySelector('[data-keep="add-title"]');
    if (box) box.focus();
  } });
}

async function sendItem() {
  const a = adding, title = a.title.trim(), wants = a.wants.trim();
  if (a.busy || !title || !wants) return;
  a.busy = true; a.error = ""; render();
  try {
    const r = await call("desk_add", { problem, title, wants });
    adding = null; added = { title: r.title || title, had: !r.new };
    if (r.task) picked = r.task;
    await reload();
  } catch (e) { a.error = "It wasn't added: " + e.message; a.busy = false; }
  render();
}

function addBox() {
  if (added) return el("div", { class: "banner ok", role: "status", text: added.had ? `"${added.title}" is on the board already, in the same words.` : `Added "${added.title}". ${nextUp()}` });
  const a = adding;
  if (!a || !mayAdd()) return null;
  const go = el("button", { class: "btn pri", type: "submit", text: a.busy ? "Adding…" : "Add it" });
  const ready = () => { go.disabled = a.busy || !a.title.trim() || !a.wants.trim(); };
  ready();
  return el("form", { class: "card additem", onsubmit: (e) => { e.preventDefault(); sendItem(); } },
    el("div", {}, el("h2", { text: "What should be built?" }), el("span", { class: "muted", text: "Two sentences are enough. " + nextUp() })),
    el("label", {}, el("b", { text: "Title" }), el("input", { type: "text", maxlength: 120, "data-keep": "add-title", disabled: a.busy, value: a.title, placeholder: "Search finds words with accents",
      oninput: (e) => { a.title = e.target.value; ready(); } })),
    el("label", {}, el("b", { text: "What should be true once it is done?" }), el("textarea", { rows: 4, maxlength: 4000, "data-keep": "add-wants", disabled: a.busy, text: a.wants, placeholder: "Someone who searches for cafe also finds café. Exact matches still come first.",
      oninput: (e) => { a.wants = e.target.value; ready(); } })),
    el("p", { class: "muted", text: "You can't change the words later, and " + (status.visibility === "public" ? "anyone can read them, signed in or not." : (config.project ? "everybody in your team can read them." : "every member of this problem can read them.")) }),
    a.error ? el("div", { class: "banner err", role: "alert", text: a.error }) : null,
    el("div", { class: "chips" }, go, el("button", { class: "btn", type: "button", disabled: a.busy, text: "Cancel", onclick: () => { adding = null; render(); } })));
}
