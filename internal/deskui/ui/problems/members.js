// Who works on a problem and who owns it: an owner sees the members, adds people by the
// id that the join page shows each of them, makes some of them owners too, and takes them
// off again (docs/problems.md, "Who works on a problem"). It is flyerbase desk members, without a terminal.
// Uses ../shared/common.js, and status, problem, problems, render and reload from
// problem.js, and mayOwn from add.js.
"use strict";

// What the owner has open: {list, owners, product, first, id, sure, what, busy, error, done}, or
// null. list is null until the desk has said who they are, first is who opened the
// problem, and product are its product owners. sure is the one they are about to change, and what is what to do with them.
let crew = null;

function membersButton() {
  if (crew || config.project || !mayOwn() || !tools.has("desk_members")) return null;
  return el("button", { class: "btn", type: "button", "data-keep": "members-open", text: "Who works on it", onclick: () => {
    crew = { list: null, owners: [], product: [], first: "", id: "", sure: "", what: "", busy: false, error: "", done: "" };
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
    m.list = r.members || []; m.owners = r.owners || []; m.product = r.productOwners || []; m.first = r.owner || ""; m.sure = "";
    const lost = (r.stopped || []).length;
    if (change.add) { m.id = ""; m.done = (r.added || []).length ? "Added. They can go on from the join page now." : "Nothing to add: they work on it already."; }
    if (change.remove) m.done = "Taken off." + (lost ? ` ${lost} task${lost === 1 ? " they had is" : "s they had are"} free again.` : " They had no task.");
    if (change.addOwners) m.done = "They own it too now.";
    if (change.addProductOwners) m.done = "They are a product owner now, and can add items.";
    if (change.removeProductOwners) m.done = "They are a member only now, and can't add items any more.";
    if (change.removeOwners) m.done = "They are a member only now.";
    // The list stays as it was then, so that whoever still has a task can be taken off once more.
  } catch (e) { m.error = (Object.keys(change).length ? "That didn't work: " : "The members couldn't be read: ") + e.message; }
  m.busy = false;
  if (crew !== m) return; // closed, or another problem was picked
  render();
  if (Object.keys(change).length) await reload();
}

// CHANGES are what an owner does with somebody who works on the problem: the button, the
// question before it, the yes, and what goes to the desk.
const CHANGES = {
  own: { button: "Make an owner", label: "Make an owner: ", yes: "Yes, make them an owner", doing: "Making them an owner…", send: "addOwners",
    ask: "Make them an owner? They can then do all that you can: add items, approve releases, change the problem and say who works on it and who owns it. That includes making you a member only, unless you opened it." },
  product: { button: "Make a product owner", label: "Make a product owner: ", yes: "Yes, make them a product owner", doing: "Making them a product owner…", send: "addProductOwners",
    ask: "Make them a product owner? They can then add items, which agents start on, and nothing else that members can't. Releases, the problem's budget and who works on it stay with its owners." },
  noproduct: { button: "Make a member only", label: "Make a member only: ", yes: "Yes, a member only", doing: "Changing it…", send: "removeProductOwners",
    ask: "Make them a member only? They keep their work, and can't add items any more. What they added stays." },
  member: { button: "Make a member only", label: "Make a member only: ", yes: "Yes, a member only", doing: "Changing it…", send: "removeOwners",
    ask: "Make them a member only? They keep their work, and can't add items, approve a release or change the problem any more." },
  off: { button: "Take off", label: "Take off ", yes: "Yes, take them off", doing: "Taking them off…", send: "remove",
    ask: "Take them off? They get no more work and lose at once what they have. What they handed in stays." },
};

function memberRow(m, id) {
  const owns = m.owners.includes(id), product = m.product.includes(id), me = id === viewer(), c = m.sure === id ? CHANGES[m.what] : null;
  const open = (what) => el("button", { class: "btn", type: "button", disabled: m.busy, "aria-label": CHANGES[what].label + id, text: CHANGES[what].button,
    onclick: () => { m.sure = id; m.what = what; m.done = ""; render(); } });
  return el("li", {}, el("span", {}, el("span", { class: "mono", text: id }), el("span", { class: "muted", text: [me ? "you" : "", owns ? "owner" : "", product ? "product owner" : ""].filter(Boolean).map((t) => " · " + t).join("") })),
    c ? el("p", { text: c.ask }) : null,
    el("div", { class: "chips" }, c
      ? [el("button", { class: "btn pri", type: "button", disabled: m.busy, "data-keep": "member-sure", text: m.busy ? c.doing : c.yes, onclick: () => changeMembers({ [c.send]: [id] }) }),
        el("button", { class: "btn", type: "button", disabled: m.busy, text: "Leave it", onclick: () => { m.sure = ""; render(); } })]
      : [...(owns ? ["member"] : [product ? "noproduct" : "product", "own"]), "off"].map(open)));
}

// firstRow is whoever opened the problem, for its other owners: nobody changes that.
function firstRow(m) {
  if (!m.first || m.first === viewer()) return null;
  return el("li", {}, el("span", {}, el("span", { class: "mono", text: m.first }), el("span", { class: "muted", text: " · opened it, and stays its owner" })));
}

function membersBox() {
  const m = crew;
  if (!m) return null;
  const go = el("button", { class: "btn pri", type: "submit", text: m.busy && m.id ? "Adding…" : "Add them" });
  const ready = () => { go.disabled = m.busy || !m.id.trim(); };
  ready();
  return el("section", { class: "card additem members" },
    el("div", { class: "cardhead" }, el("div", {}, el("h2", { text: "Who works on it" }), el("span", { class: "muted", text: "besides " + (m.first && m.first !== viewer() ? "" : "you and ") + "the house agents; only owners can change this" })),
      el("button", { class: "btn", type: "button", text: "Close", onclick: () => { crew = null; render(); } })),
    m.list ? m.list.length ? el("ul", {}, [firstRow(m), ...m.list.map((id) => memberRow(m, id))].filter(Boolean)) : el("p", { text: "Nobody else yet." }) : m.error ? null : el("p", { class: "muted", text: "Loading…" }),
    el("form", { onsubmit: (e) => { e.preventDefault(); if (!m.busy && m.id.trim()) changeMembers({ add: [m.id.trim()] }); } },
      el("label", {}, el("b", { text: "Add someone by their id" }), el("input", { type: "text", maxlength: 128, autocomplete: "off", autocapitalize: "off", spellcheck: "false", "data-keep": "member-id", disabled: m.busy, value: m.id,
        oninput: (e) => { m.id = e.target.value; ready(); } })),
      el("p", { class: "muted" }, "They sign in on the ", el("a", { href: "../join/", text: "join page" }), ", which shows them their id to send to you. It is never an email address."
        + (status.visibility === "public" ? " Anyone can read the ids of a public problem's members." : "")),
      el("p", { class: "muted", text: (status.holdMembers ? "They and their agents can then take tasks, attack tests and read changes. They write no tests, and what they make waits for an owner's look before other people's agents get it."
        : "They and their agents can then write tests, take tasks, attack tests and read changes.") + " They can't add items or approve a release, unless you make them a product owner, who adds items, or an owner, who does both." }),
      el("div", { class: "chips" }, go)),
    m.done ? el("div", { class: "banner ok", role: "status", text: m.done }) : null,
    m.error ? el("div", { class: "banner err", role: "alert", text: m.error }) : null);
}
