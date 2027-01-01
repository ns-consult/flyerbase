// An app's data, for whoever owns it: its collections, their entries, and one entry to read,
// change or delete. config.project.data says where: [{name, at}], one for the app and one for
// its beta. at serves the parts of the Data API that this page uses, and whoever serves it
// says who may (internal/boards, data.go). Uses ../shared/common.js.
"use strict";

const PAGE = 25;
const S = {
  place: 0, // which of config.project.data
  parent: "", // the entry whose collections these are, or "" for the app's own
  collections: null, collection: "",
  docs: [], cursor: "", find: null, // {field, value}
  open: null, // the entry on show
  editing: false, removing: false, busy: false, error: "", said: "",
};
// turn counts what was asked for, so that a late answer to an earlier question is dropped.
let turn = 0;

const places = () => (config.project && config.project.data) || [];
const idOf = (path) => path.slice(path.lastIndexOf("/") + 1);
const encoded = (path) => path.split("/").map(encodeURIComponent).join("/");
// plain are the fields that a change can name as they are. A dot or a comma means something there.
const plain = (name) => /^[A-Za-z_][A-Za-z0-9_]*$/.test(name);

async function api(method, at, body, headers) {
  const r = await fetch(`${places()[S.place].at}/v1/${at}`, { method, headers: { ...(body ? { "Content-Type": "application/json" } : {}), ...headers }, body: body && JSON.stringify(body) })
    .catch(() => { throw new Error("There is no answer. Look whether you are online, and try again."); });
  const json = /json/.test(r.headers.get("Content-Type") || "");
  const b = json ? await r.json().catch(() => ({})) : {};
  if (r.ok && json) return b;
  // Whoever serves this page shows a page of its own to somebody who isn't in any more.
  if (r.ok) throw new Error("You are signed out. Load this page again to sign in.");
  if (r.status === 403 && at === "query") throw new Error(`The app's rules don't let this page at ${S.collection}. If you see this the first time that you open the page, try again in a minute.`);
  const why = typeof b.error === "string" ? b.error : b.error?.message || `The app's data answered ${r.status}.`;
  const e = new Error(r.status === 409 || r.status === 412 ? "Somebody changed this entry meanwhile. It is read again below: look at it, and change it once more." : why);
  e.status = r.status;
  throw e;
}

// shown is a value in one line, for the table.
function shown(v) {
  if (v === undefined) return "";
  if (v === true) return "Yes";
  if (v === false) return "No";
  if (v === null) return "–";
  return typeof v === "object" ? JSON.stringify(v) : String(v);
}

const KNOWN = ["title", "name", "displayName", "email", "text", "status"];
// columns are the fields that say most about the entries: what people call things first, and
// then those that most entries have something in, words before numbers.
function columns(docs) {
  const rank = new Map();
  for (const d of docs) {
    for (const [k, v] of Object.entries(d.data || {})) {
      const empty = v === null || v === "" || (typeof v === "object" && !Object.keys(v).length);
      rank.set(k, (rank.get(k) || 0) + (empty ? 0.01 : typeof v === "number" ? 0.8 : typeof v === "object" ? 0.5 : 1));
    }
  }
  const known = (k) => (KNOWN.includes(k) ? KNOWN.indexOf(k) : KNOWN.length);
  return [...rank].sort((a, b) => known(a[0]) - known(b[0]) || b[1] - a[1] || a[0].localeCompare(b[0])).map(([k]) => k);
}

// when is the time that a number of milliseconds since 1970 most likely means, or "".
const when = (v) => (Number.isInteger(v) && v > 1e12 && v < 3e12 ? new Date(v).toLocaleString() : "");

async function work(f) {
  const mine = ++turn;
  S.busy = true; S.error = ""; render();
  try { await f(() => mine === turn); } catch (e) { if (mine === turn) S.error = e.message; }
  if (mine !== turn) return;
  S.busy = false; render();
}

function openPlace(place, parent = "") {
  Object.assign(S, { place, parent, collections: null, collection: "", docs: [], cursor: "", find: null, open: null, editing: false, removing: false, said: "" });
  work(async (still) => {
    const b = await api("GET", "collections" + (parent ? "?parent=" + encodeURIComponent(parent) : ""));
    if (!still()) return;
    S.collections = b.collectionIds || [];
    if (S.collections.length) { S.collection = S.collections[0]; await list(still); }
  });
}

const collectionPath = () => (S.parent ? S.parent + "/" : "") + S.collection;

async function list(still, more) {
  const q = { collection: collectionPath(), limit: PAGE };
  if (S.find) q.where = [{ field: S.find.field, op: "==", value: S.find.value }];
  if (more) q.startAfter = S.cursor;
  else q.consistency = "strong";
  const b = await api("POST", "query", q);
  if (!still()) return;
  S.docs = more ? S.docs.concat(b.documents || []) : b.documents || [];
  S.cursor = b.nextCursor || "";
}

function openCollection(name) {
  Object.assign(S, { collection: name, docs: [], cursor: "", find: null, open: null, editing: false, removing: false, said: "" });
  work((still) => list(still));
}

function show(doc) {
  Object.assign(S, { open: doc, editing: false, removing: false, said: "", error: "" });
  render();
  document.getElementById("entry")?.scrollIntoView({ block: "nearest" });
}

// again reads an entry after a change, at least as new as version.
async function again(path, version) {
  const d = await api("GET", "documents/" + encoded(path) + (version ? "?minVersion=" + version : "?consistency=strong"));
  S.docs = S.docs.map((x) => (x.path === path ? d : x));
  if (S.open?.path === path) S.open = d;
}

// typed is what somebody wrote in a field whose value was old.
function typed(input, old) {
  if (input.type === "checkbox") return input.checked;
  if (typeof old === "string") return input.value;
  if (typeof old === "number") {
    const n = Number(input.value);
    if (!input.value.trim() || !Number.isFinite(n)) throw new Error(`${input.name} is a number.`);
    return n;
  }
  try { return JSON.parse(input.value); } catch { throw new Error(`${input.name} isn't valid JSON.`); }
}

function save(ev) {
  ev.preventDefault();
  const doc = S.open, change = {};
  try {
    for (const i of ev.target.querySelectorAll("[name]")) {
      const old = doc.data[i.name], now = typed(i, old);
      if (JSON.stringify(now) !== JSON.stringify(old)) change[i.name] = now;
    }
  } catch (e) { const at = ev.target.querySelector(".jerror"); at.textContent = e.message; at.hidden = false; return; }
  const fields = Object.keys(change);
  if (!fields.length) { S.editing = false; render(); return; }
  work(async () => {
    try {
      const b = await api("PATCH", `documents/${encoded(doc.path)}?updateMask=${fields.join(",")}`, change, { "If-Match": `"${doc.version}"` });
      await again(doc.path, b.version);
      S.editing = false; S.said = "Saved.";
    } catch (e) {
      if (e.status === 409 || e.status === 412) { S.editing = false; await again(doc.path).catch(() => {}); }
      throw e;
    }
  });
}

function remove() {
  const doc = S.open;
  work(async () => {
    try {
      await api("DELETE", "documents/" + encoded(doc.path), null, { "If-Match": `"${doc.version}"` });
    } catch (e) {
      if (e.status === 409 || e.status === 412) { S.removing = false; await again(doc.path).catch(() => {}); }
      throw e;
    }
    S.docs = S.docs.filter((d) => d.path !== doc.path);
    S.open = null; S.removing = false; S.said = `${idOf(doc.path)} is deleted.`;
  });
}

function find(ev) {
  ev.preventDefault();
  const field = ev.target.elements.field.value, text = ev.target.elements.value.value;
  if (!text) { S.find = null; } else {
    // What the field holds elsewhere says whether 5 is a number here.
    const like = S.docs.map((d) => d.data?.[field]).find((v) => v !== undefined);
    let value = text;
    if (typeof like === "number" && Number.isFinite(Number(text))) value = Number(text);
    if (typeof like === "boolean") value = /^(yes|true)$/i.test(text);
    S.find = { field, value, text };
  }
  Object.assign(S, { open: null, editing: false, removing: false, said: "" });
  work((still) => list(still));
}

function fieldView(name, v) {
  const t = S.open.types?.[name];
  return el("div", { class: "field" }, el("span", { class: "name", text: t ? `${name} · ${t}` : name }),
    el("div", { class: "value" + (v !== null && typeof v === "object" ? " mono" : ""), text: v !== null && typeof v === "object" ? JSON.stringify(v, null, 2) : shown(v) + (when(v) && ` · ${when(v)}`) || "(empty)" }));
}

// fieldInput is for a value that a person can change here. One with a type of its own, such
// as a timestamp, would lose it.
function fieldInput(name, v) {
  const types = Object.keys(S.open.types || {});
  if (!plain(name) || types.some((t) => t === name || t.startsWith(name + "."))) return fieldView(name, v);
  const id = "f-" + name;
  let input;
  if (typeof v === "boolean") input = el("input", { id, name, type: "checkbox", checked: v });
  else if (typeof v === "number") { input = el("input", { id, name, inputmode: "decimal" }); input.value = v; }
  else if (typeof v === "string" && v.length < 60 && !v.includes("\n")) { input = el("input", { id, name }); input.value = v; }
  else { input = el("textarea", { id, name, class: typeof v === "string" ? null : "mono" }); input.value = typeof v === "string" ? v : JSON.stringify(v, null, 2); }
  return el("div", { class: "field" }, el("label", { for: id, text: name }), input);
}

function entry() {
  const d = S.open;
  if (!d) return el("aside", { class: "card panel", id: "entry" }, el("p", { class: "muted", text: "Pick an entry to read it, change it or delete it." }));
  const fields = Object.entries(d.data || {}).sort(([a], [b]) => a.localeCompare(b));
  const head = [el("h2", { class: "docid", text: idOf(d.path) }), d.updateTime ? el("p", { class: "muted", text: "Changed " + ago(d.updateTime), title: new Date(d.updateTime).toLocaleString() }) : null];
  if (S.editing) {
    return el("aside", { class: "card panel", id: "entry" }, ...head, el("form", { onsubmit: save }, ...fields.map(([k, v]) => fieldInput(k, v)), el("p", { class: "jerror", role: "alert", hidden: true }),
      el("div", { class: "acts" }, el("button", { class: "btn pri", disabled: S.busy, text: S.busy ? "Saving…" : "Save" }), el("button", { class: "btn", type: "button", text: "Cancel", onclick: () => { S.editing = false; S.error = ""; render(); } }))));
  }
  const acts = S.removing
    ? [el("p", { text: `Delete this entry${S.place ? " of the beta" : ""}? Nobody can bring it back.` }),
      el("div", { class: "acts" }, el("button", { class: "btn bad", type: "button", disabled: S.busy, text: "Yes, delete it", onclick: remove }), el("button", { class: "btn", type: "button", text: "Cancel", onclick: () => { S.removing = false; render(); } }))]
    : [el("div", { class: "acts" }, el("button", { class: "btn", type: "button", text: "Change", onclick: () => { S.editing = true; S.said = ""; render(); document.querySelector("#entry [name]")?.focus(); } }),
      el("button", { class: "btn", type: "button", text: "Delete…", onclick: () => { S.removing = true; render(); } }),
      el("button", { class: "btn", type: "button", text: "Collections below it", onclick: () => openPlace(S.place, d.path) }))];
  return el("aside", { class: "card panel", id: "entry" }, ...head, ...fields.map(([k, v]) => fieldView(k, v)), ...acts);
}

function table() {
  const cols = columns(S.docs).slice(0, 5);
  if (!S.docs.length && S.error) return null;
  if (!S.docs.length) return S.busy ? el("p", { class: "muted", text: "Loading…" }) : el("p", { class: "muted", text: S.find ? `No entry has ${S.find.text} as its ${S.find.field}.` : "Nothing is in here." });
  return el("div", { class: "scroll" }, el("table", {}, el("thead", {}, el("tr", {}, el("th", { scope: "col", text: "Entry" }), cols.map((c) => el("th", { scope: "col", text: c })))),
    el("tbody", {}, S.docs.map((d) => el("tr", { "aria-selected": S.open?.path === d.path ? "true" : "false", onclick: () => show(d) },
      el("td", {}, el("button", { type: "button", text: idOf(d.path) })), cols.map((c) => el("td", { text: shown(d.data?.[c]), title: when(d.data?.[c]) || shown(d.data?.[c]).slice(0, 300) })))))));
}

function findForm() {
  const names = columns(S.docs).filter(plain);
  if (S.find && !names.includes(S.find.field)) names.unshift(S.find.field);
  if (!names.length) return null;
  const value = el("input", { name: "value", "aria-label": "Value", placeholder: "exactly this" });
  value.value = S.find?.text || "";
  return el("form", { class: "find", onsubmit: find }, el("label", { for: "field", text: "Find where" }),
    el("select", { id: "field", name: "field" }, names.map((n) => el("option", { value: n, selected: S.find?.field === n, text: n }))), "is", value, el("button", { class: "btn", text: "Find" }),
    S.find ? el("button", { class: "btn", type: "button", text: "Show all", onclick: () => openCollection(S.collection) }) : null);
}

function render() {
  const main = document.getElementById("main"), ps = places();
  if (!ps.length) {
    main.replaceChildren(el("h1", { text: "Data" }), el("p", { class: "muted", text: config.project?.dataWhy || "There is no data to show here." }));
    return;
  }
  const seg = ps.length > 1 ? el("div", { class: "seg", role: "group", "aria-label": "Whose data" }, ps.map((p, i) => el("button", { type: "button", "aria-pressed": i === S.place ? "true" : "false", text: p.name, onclick: () => openPlace(i) }))) : null;
  const crumbs = S.parent ? el("nav", { class: "crumbs", "aria-label": "Where you are" }, el("button", { type: "button", text: "All data", onclick: () => openPlace(S.place) }), "›", el("span", { text: "below " + S.parent })) : null;
  const out = [el("div", { class: "dhead" }, el("h1", { text: "Data" }), seg),
    el("p", { class: "muted", text: S.place ? "What is in the beta. It is for trying things, and apart from the app's." : "What the people who use the app have put in. A change here counts at once, for everybody." }), crumbs];
  if (S.error) out.push(el("div", { class: "banner err", role: "alert" }, S.error, " ", S.docs.length ? null : el("button", { class: "btn", type: "button", text: "Try again", onclick: () => (S.collection ? openCollection(S.collection) : openPlace(S.place, S.parent)) })));
  if (S.said) out.push(el("div", { class: "banner ok", role: "status", text: S.said }));
  if (!S.collections) { if (S.busy) out.push(el("p", { class: "muted", text: "Loading… An app that slept takes some seconds." })); } else if (!S.collections.length) {
    out.push(el("p", { text: S.parent ? "There is nothing below this entry." : "There is no data yet. It shows here as soon as somebody adds something in the app." }));
  } else {
    out.push(el("div", { class: "cols", role: "group", "aria-label": "Collections" }, S.collections.map((c) => el("button", { type: "button", "aria-pressed": c === S.collection ? "true" : "false", text: c, onclick: () => openCollection(c) }))));
    out.push(el("div", { class: "split2" }, el("div", { class: "areas" }, findForm(), table(),
      S.cursor ? el("button", { class: "btn", type: "button", disabled: S.busy, text: S.busy ? "Loading…" : "Show more", onclick: () => work((still) => list(still, true)) }) : null), entry()));
  }
  main.replaceChildren(...out.filter(Boolean));
}

document.addEventListener("DOMContentLoaded", async () => {
  await loadConfig();
  renderWho();
  if (places().length) openPlace(0); else render();
});
