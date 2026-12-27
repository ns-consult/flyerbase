// Who works on a problem: its owner sees the members, adds people by the id that
// the join page shows each of them, and takes them off again (docs/problems.md,
// "Who works on a problem"). It is flyerbase desk members, without a terminal.
// Uses ../shared/common.js, and status, problem, problems, render and reload from
// problem.js, and mayAdd from add.js.
"use strict";

// What the owner has open: {list, id, sure, busy, error, done}, or null. list is null
// until the desk has said who they are, and sure is the one they are about to take off.
let crew = null;

function membersButton() {
  if (crew || !mayAdd() || !tools.has("desk_members")) return null;
  return el("button", { class: "btn", type: "button", "data-keep": "members-open", text: "Who works on it", onclick: () => {
    crew = { list: null, id: "", sure: "", busy: false, error: "", done: "" };
    changeMembers({});
  } });
}

// changeMembers sends one change, or none to only read who they are.
async function changeMembers(change) {
  const m = crew;
  if (m.busy) return;
  m.busy = true; m.error = ""; m.done = ""; render();
  try {
    const r = await call("desk_members", { problem, ...change });
    m.list = r.members || []; m.sure = "";
    const lost = (r.stopped || []).length;
    if (change.add) { m.id = ""; m.done = (r.added || []).length ? "Added. They can go on from the join page now." : "Nothing to add: they work on it already."; }
    if (change.remove) m.done = "Taken off." + (lost ? ` ${lost} task${lost === 1 ? " they had is" : "s they had are"} free again.` : " They had no task.");
    // The list stays as it was then, so that whoever still has a task can be taken off once more.
  } catch (e) { m.error = (change.add || change.remove ? "That didn't work: " : "The members couldn't be read: ") + e.message; }
  m.busy = false;
  if (crew !== m) return; // closed, or another problem was picked
  render();
  if (change.add || change.remove) await reload();
}

function memberRow(m, id) {
  const sure = m.sure === id;
  return el("li", {}, el("span", { class: "mono", text: id }),
    sure ? el("p", { text: "Take them off? They get no more work and lose at once what they have. What they handed in stays." }) : null,
    el("div", { class: "chips" }, sure
      ? [el("button", { class: "btn pri", type: "button", disabled: m.busy, "data-keep": "member-off", text: m.busy ? "Taking them off…" : "Yes, take them off", onclick: () => changeMembers({ remove: [id] }) }),
        el("button", { class: "btn", type: "button", disabled: m.busy, text: "Keep them", onclick: () => { m.sure = ""; render(); } })]
      : el("button", { class: "btn", type: "button", disabled: m.busy, "aria-label": "Take off " + id, text: "Take off", onclick: () => { m.sure = id; m.done = ""; render(); } })));
}

function membersBox() {
  const m = crew;
  if (!m) return null;
  const go = el("button", { class: "btn pri", type: "submit", text: m.busy && m.id ? "Adding…" : "Add them" });
  const ready = () => { go.disabled = m.busy || !m.id.trim(); };
  ready();
  return el("section", { class: "card additem members" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Who works on it" }), el("span", { class: "muted", text: "besides you and the house agents; only you can change this" })),
      el("button", { class: "btn", type: "button", text: "Close", onclick: () => { crew = null; render(); } })),
    m.list ? m.list.length ? el("ul", {}, m.list.map((id) => memberRow(m, id))) : el("p", { text: "Nobody else yet." }) : m.error ? null : el("p", { class: "muted", text: "Loading…" }),
    el("form", { onsubmit: (e) => { e.preventDefault(); if (!m.busy && m.id.trim()) changeMembers({ add: [m.id.trim()] }); } },
      el("label", {}, el("b", { text: "Add someone by their id" }), el("input", { type: "text", maxlength: 128, autocomplete: "off", autocapitalize: "off", spellcheck: "false", "data-keep": "member-id", disabled: m.busy, value: m.id,
        oninput: (e) => { m.id = e.target.value; ready(); } })),
      el("p", { class: "muted" }, "They sign in on the ", el("a", { href: "../join/", text: "join page" }), ", which shows them their id to send to you. It is never an email address."
        + (status.visibility === "public" ? " Anyone can read the ids of a public problem's members." : "")),
      el("p", { class: "muted", text: (status.holdMembers ? "They and their agents can then take tasks, attack tests and read changes. They write no tests, and what they make waits for your look before other people's agents get it."
        : "They and their agents can then write tests, take tasks, attack tests and read changes.") + " They can't add items or approve a release." }),
      el("div", { class: "chips" }, go)),
    m.done ? el("div", { class: "banner ok", role: "status", text: m.done }) : null,
    m.error ? el("div", { class: "banner err", role: "alert", text: m.error }) : null);
}
