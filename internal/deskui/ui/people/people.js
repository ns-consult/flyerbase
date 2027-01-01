// The accounts of the people who use an app, for whoever owns it: block one, sign it out
// everywhere, or delete it. config.project.data says where, as for data/data.js, and
// config.project.list = {href, text} leads to where it is said who may sign in, if there is such
// a page. Uses ../shared/common.js.
"use strict";

const PAGE = 50;
const S = { place: 0, users: [], next: "", email: "", typed: "", open: "", removing: false, busy: false, loaded: false, error: "", said: "" };
// turn counts what was asked for, so that a late answer to an earlier question is dropped.
let turn = 0;

const places = () => (config.project && config.project.data) || [];
const api = (call, body) => askApp(places()[S.place].at, "POST", "auth/v1/accounts:" + call, body);
const nameOf = (u) => u.displayName || u.email || (u.anonymous ? "Without an account" : "No address");

async function work(f) {
  const mine = ++turn;
  S.busy = true; S.error = ""; S.said = ""; render();
  try { await f(() => mine === turn); } catch (e) { if (mine === turn) S.error = e.message; }
  if (mine !== turn) return;
  S.busy = false; render();
}

function load(more) {
  if (!more) Object.assign(S, { users: [], next: "", open: "", removing: false, loaded: false });
  work(async (still) => {
    const b = S.email ? await api("lookup", { email: S.email }) : await api("list", { pageSize: PAGE, ...(more ? { pageToken: S.next } : {}) });
    if (!still()) return;
    S.users = (more ? S.users : []).concat(b.users || []);
    S.next = b.nextPageToken || "";
    S.loaded = true;
  });
}

// act does something to an account, and reads it again.
function act(u, call, body, said) {
  work(async () => {
    await api(call, { uid: u.uid, ...body });
    if (call === "delete") {
      S.users = S.users.filter((x) => x.uid !== u.uid);
      Object.assign(S, { open: "", removing: false });
    } else {
      const b = await api("lookup", { uid: u.uid });
      S.users = S.users.map((x) => (x.uid === u.uid ? b.users?.[0] || x : x));
    }
    S.said = said;
  });
}

const fact = (name, value) => (value ? el("div", { class: "field" }, el("span", { class: "name", text: name }), el("div", { class: "value", text: value })) : null);

function person() {
  const u = S.users.find((x) => x.uid === S.open);
  if (!u) return el("aside", { class: "card panel", id: "entry" }, el("p", { class: "muted", text: "Pick somebody to see more, block them or delete their account." }));
  const button = (text, onclick, cls) => el("button", { class: "btn" + (cls || ""), type: "button", disabled: S.busy, text, onclick });
  return el("aside", { class: "card panel", id: "entry" }, el("h2", { class: "docid", text: nameOf(u) }),
    u.disabled ? el("p", {}, el("span", { class: "chip", text: "Blocked" })) : null,
    fact("Email", u.email && u.email + (u.emailVerified ? "" : " (not confirmed)")), fact("First here", new Date(u.createdAt).toLocaleString()),
    fact("Roles", (u.roles || []).join(", ")), fact("Id in the app's data", u.uid),
    ...(S.removing
      ? [el("p", { text: `Delete the account of ${nameOf(u)}? Nobody can bring it back. What they put into the app stays. If the app lets them in, they can start anew.` }),
        el("div", { class: "acts" }, button("Yes, delete it", () => act(u, "delete", {}, "The account is deleted."), " bad"), button("Cancel", () => { S.removing = false; render(); }))]
      : [el("div", { class: "acts" },
        u.disabled ? button("Let them in again", () => act(u, "setDisabled", { disabled: false }, `${nameOf(u)} can sign in again.`))
          : button("Block", () => act(u, "setDisabled", { disabled: true }, `${nameOf(u)} is out, and can't sign in until you let them in again.`)),
        button("Sign out everywhere", () => act(u, "signOut", {}, `${nameOf(u)} has to sign in again on every device.`)),
        button("Delete…", () => { S.removing = true; render(); }))]));
}

function table() {
  if (!S.users.length) return el("p", { class: "muted", text: S.busy ? "Loading… An app that slept takes some seconds." : S.email ? "Nobody has an account with this address." : "Nobody has signed in yet." });
  return el("div", { class: "scroll" }, el("table", {}, el("thead", {}, el("tr", {}, ["Person", "Email", "First here", ""].map((c) => el("th", { scope: "col", text: c })))),
    el("tbody", {}, S.users.map((u) => el("tr", { "aria-selected": u.uid === S.open ? "true" : "false", onclick: () => { Object.assign(S, { open: u.uid, removing: false, said: "" }); render(); document.getElementById("entry").scrollIntoView({ block: "nearest" }); } },
      el("td", {}, el("button", { type: "button", text: nameOf(u) })), el("td", { text: u.email }), el("td", { text: ago(u.createdAt), title: new Date(u.createdAt).toLocaleString() }), el("td", { text: u.disabled ? "Blocked" : "" }))))));
}

function render() {
  const main = document.getElementById("main"), ps = places(), p = config.project || {};
  if (!ps.length) {
    main.replaceChildren(el("h1", { text: "People" }), el("p", { class: "muted", text: p.dataWhy || "There are no accounts to show here." }));
    return;
  }
  const seg = ps.length > 1 ? el("div", { class: "seg", role: "group", "aria-label": "Whose accounts" }, ps.map((x, i) => el("button", { type: "button", "aria-pressed": i === S.place ? "true" : "false", text: x.name, onclick: () => { S.place = i; S.email = S.typed = ""; load(); } }))) : null;
  const email = el("input", { name: "email", type: "email", "aria-label": "Email address", placeholder: "friend@example.com", oninput: (ev) => { S.typed = ev.target.value; } });
  email.value = S.typed;
  const out = [el("div", { class: "dhead" }, el("h1", { text: "People" }), seg),
    el("p", { class: "muted" }, S.place ? "Who has signed in to the beta. It has accounts of its own. " : "Who has signed in to the app. ", p.list ? el("a", { href: p.list.href, text: p.list.text }) : null),
    S.error ? el("div", { class: "banner err", role: "alert" }, S.error, " ", S.loaded ? null : el("button", { class: "btn", type: "button", text: "Try again", onclick: () => load() })) : null,
    S.said ? el("div", { class: "banner ok", role: "status", text: S.said }) : null];
  if (S.loaded || S.busy) {
    out.push(el("div", { class: "split2" }, el("div", { class: "areas" },
      el("form", { class: "find", onsubmit: (ev) => { ev.preventDefault(); S.email = ev.target.elements.email.value.trim(); load(); } }, email, el("button", { class: "btn", text: "Find" }),
        S.email ? el("button", { class: "btn", type: "button", text: "Show all", onclick: () => { S.email = S.typed = ""; load(); } }) : null),
      table(), S.next ? el("button", { class: "btn", type: "button", disabled: S.busy, text: S.busy ? "Loading…" : "Show more", onclick: () => load(true) }) : null), person()));
  }
  const typing = document.activeElement?.name === "email";
  main.replaceChildren(...out.filter(Boolean));
  if (typing) email.focus();
}

document.addEventListener("DOMContentLoaded", async () => {
  await loadConfig();
  renderWho();
  if (places().length) load(); else render();
});
