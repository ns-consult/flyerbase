// The app. Make it yours here: its name, its columns, what a card shows. New
// fields go in rules/schema.cedarschema too.
import { Flyerbase } from "/sdk/index.js";

const APP = {
  name: "Our list",
  placeholder: "What needs doing?",
  columns: { todo: "To do", doing: "Doing", done: "Done" },
};

const $ = (id) => document.getElementById(id);
const el = (tag, props = {}, ...kids) => {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...kids);
  return e;
};

const me = new URLSearchParams(location.search).get("me") || "you";
document.title = APP.name;
$("name").textContent = APP.name;
$("me").textContent = me;
$("add").elements.title.placeholder = APP.placeholder;

// The emulator trusts these claims. On a real environment the Auth API signs them.
const utf8 = (s) => String.fromCharCode(...new TextEncoder().encode(s));
const token = btoa(utf8(JSON.stringify({ sub: me }))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
const { url } = await (await fetch("/config.json")).json();
const db = new Flyerbase({ url, token: () => token });
const items = db.collection("items");

const attempt = async (write) => {
  $("error").textContent = "";
  try {
    await write();
  } catch (e) {
    $("error").textContent = e.status === 403 ? "The rules don't allow that." : e.message;
  }
};

const seen = new Map();
function card(d) {
  const it = d.data();
  const mine = it.by === "assistant";
  const c = el("article", { className: "card" + (mine ? " card--assistant" : "") });
  const version = JSON.stringify(it);
  if (seen.size && seen.get(d.id) !== version) c.classList.add("card--new");
  c.append(el("h3", { textContent: it.title }));
  if (it.note) c.append(el("p", { textContent: it.note }));
  c.append(el("small", { textContent: `last changed by ${mine ? "your AI assistant" : it.by}` }));
  if (it.ask) {
    c.append(el("div", { className: "ask" },
      el("p", { textContent: `Your assistant asks: ${it.ask}` }),
      el("button", { textContent: "Yes, delete it", onclick: () => attempt(() => items.doc(d.id).delete()) }),
      el("button", { className: "quiet", textContent: "No, keep it", onclick: () => attempt(() => items.doc(d.id).update({ ask: "", by: me })) })));
  }
  const status = el("select", { ariaLabel: `Status of ${it.title}`, onchange: (e) => attempt(() => items.doc(d.id).update({ status: e.target.value, by: me })) },
    ...Object.entries(APP.columns).map(([v, t]) => el("option", { value: v, textContent: t, selected: v === it.status })));
  c.append(el("footer", {}, status, el("button", { className: "quiet", textContent: "Delete", ariaLabel: `Delete ${it.title}`, onclick: () => attempt(() => items.doc(d.id).delete()) })));
  return c;
}

items.orderBy("at").limit(200).onSnapshot((snap) => {
  $("live").textContent = "live";
  const known = Object.keys(APP.columns);
  $("board").replaceChildren(...known.map((status, i) => el("section", {},
    el("h2", { textContent: APP.columns[status] }),
    ...snap.docs.filter((d) => d.data().status === status || (i === 0 && !known.includes(d.data().status))).map(card))));
  seen.clear();
  for (const d of snap.docs) seen.set(d.id, JSON.stringify(d.data()));
}, (e) => {
  $("live").textContent = "not connected";
  $("error").textContent = e.message;
});

$("add").onsubmit = (e) => {
  e.preventDefault();
  const title = e.target.elements.title.value.trim();
  if (!title) return;
  e.target.reset();
  attempt(() => items.doc().create({ title, status: Object.keys(APP.columns)[0], by: me, at: Date.now() }));
};
